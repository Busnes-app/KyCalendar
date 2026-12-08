package contentkey

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

type sharingActor struct {
	id         string
	dev        *VerifiedDevice
	bundles    []Record
	devs       []Record
	slots      []Record
	prevKeys   []PreviousKeyRow
	acctKeys   map[uint64]*KeyPair
	storedSlot []Slot
}

func newSharingActor(t *testing.T, id string, isAdmin bool) *sharingActor {
	t.Helper()
	in := VerifiedEnrollIn{
		Org: tOrg, Account: id, Email: id + "@example.com",
		DeviceID: id + "-d1", ClientKind: "bridge",
		DeviceSlotID: "slot-" + id + "-d1", RecoverySlotID: "slot-" + id + "-rec",
		IsOrgAdmin: isAdmin,
	}
	if !isAdmin {
		in.PersonalCalendarID = "cal-" + id
		in.DefaultTaskListID = "tasks-" + id
	}
	dev, res, err := EnrollVerified(in)
	if err != nil {
		t.Fatalf("EnrollVerified(%s): %v", id, err)
	}
	a := &sharingActor{
		id:       id,
		dev:      dev,
		bundles:  []Record{roundTripRecord(t, res.Bundle)},
		devs:     []Record{roundTripRecord(t, *res.DeviceRecord)},
		acctKeys: map[uint64]*KeyPair{dev.AccountVer: dev.AccountKey},
	}
	for _, sl := range res.Slots {
		a.slots = append(a.slots, roundTripRecord(t, sl.Descriptor))
		a.storedSlot = append(a.storedSlot, sl.Slot)
	}
	return a
}

func (a *sharingActor) account(t *testing.T) *Account {
	t.Helper()
	bc := VerifyBundles(tOrg, a.id, a.bundles)
	if len(bc.Refused) != 0 {
		t.Fatalf("VerifyBundles(%s) refused: %v", a.id, bc.Refused)
	}
	dc := VerifyDeviceChain(tOrg, a.id, bc.Identities, a.devs)
	if len(dc.Refused) != 0 {
		t.Fatalf("VerifyDeviceChain(%s) refused: %v", a.id, dc.Refused)
	}
	return &Account{Bundles: bc, Devices: dc}
}

func (a *sharingActor) latestBundle(t *testing.T) Record {
	t.Helper()
	b, ok := a.account(t).Bundles.Head()
	if !ok {
		t.Fatalf("%s has no single bundle head", a.id)
	}
	return b
}

func (a *sharingActor) safetyNumber(t *testing.T) SafetyNumber {
	t.Helper()
	b := a.latestBundle(t)
	sn, err := IdentitySafetyNumber(tOrg, a.id, b.FieldInt("identity key version"), b.Field("identity public key"))
	if err != nil {
		t.Fatalf("IdentitySafetyNumber(%s): %v", a.id, err)
	}
	return sn
}

func (a *sharingActor) resetIdentity(t *testing.T) {
	t.Helper()
	acct := a.account(t)
	sc := VerifySlotChain(tOrg, a.id, acct.Bundles.Identities, acct.Devices, a.slots)
	res, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: a.id, Email: a.dev.Email,
		NewDeviceID: a.id + "-d2", NewClientKind: "android",
		NewDeviceSlotID: "slot-" + a.id + "-d2", NewRecoverySlotID: "slot-" + a.id + "-rec2",
		Bundles: acct.Bundles, Devices: acct.Devices, Slots: sc,
		DeviceRevokeCutoffs: map[string][]Cutoff{
			a.dev.DeviceID: {{ChainID: ChainID("device", a.id), Head: acct.Devices.Heads[0], Current: true}},
		},
	})
	if err != nil {
		t.Fatalf("ResetIdentity(%s): %v", a.id, err)
	}
	a.dev = res.Device
	a.bundles = append(a.bundles, roundTripRecord(t, res.Bundle))
	for _, r := range res.DeviceRecords {
		a.devs = append(a.devs, roundTripRecord(t, r))
	}
	for _, r := range res.SlotRecords {
		a.slots = append(a.slots, roundTripRecord(t, r))
	}
	a.acctKeys[res.Device.AccountVer] = res.Device.AccountKey
}

func (a *sharingActor) revokeDeviceRotateAccount(t *testing.T) {
	t.Helper()
	// Add a second device first, then revoke the first so the account key rotates to v2
	// with a signed previous-key row (EE9(1)).
	acct := a.account(t)
	sc := VerifySlotChain(tOrg, a.id, acct.Bundles.Identities, acct.Devices, a.slots)
	kp2, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	// Sign a device add + revoke directly using EnrollVerified-compatible RevokeDevice after AddDevice.
	existingLP, err := a.dev.LinkParty()
	if err != nil {
		t.Fatal(err)
	}
	newSign := nameKey(t, a.id+"/d2")
	newLP := LinkParty{
		Role: LinkNew, DeviceID: a.id + "-d2",
		XWingKey: kp2.PublicKey(), SigningKey: newSign.Public().Bytes(), ClientKind: "android",
	}
	l1, c1, err := NewLink(existingLP)
	if err != nil {
		t.Fatal(err)
	}
	l2, c2, err := NewLink(newLP)
	if err != nil {
		t.Fatal(err)
	}
	rev1, err := l1.PeerCommitted(c2)
	if err != nil {
		t.Fatal(err)
	}
	rev2, err := l2.PeerCommitted(c1)
	if err != nil {
		t.Fatal(err)
	}
	sas1, err := l1.PeerRevealed(tOrg, a.id, rev2)
	if err != nil {
		t.Fatal(err)
	}
	sas2, err := l2.PeerRevealed(tOrg, a.id, rev1)
	if err != nil {
		t.Fatal(err)
	}
	addRes, err := AddDevice(AddDeviceIn{
		Existing: a.dev, Link: l1, Peer: rev2, ConfirmedSAS: sas1,
		NewSlotID: "slot-" + a.id + "-d2",
		Bundles:   acct.Bundles, Devices: acct.Devices, Slots: sc,
	})
	if err != nil {
		t.Fatalf("AddDevice(%s): %v", a.id, err)
	}
	a.devs = append(a.devs, roundTripRecord(t, addRes.DeviceRecord))
	a.slots = append(a.slots, roundTripRecord(t, addRes.SlotRecord))
	a.bundles = append(a.bundles, roundTripRecord(t, addRes.Bundle))
	a.storedSlot = append(a.storedSlot, Slot{ID: "slot-" + a.id + "-d2", Kind: "device", PublicKey: kp2.PublicKey()})

	acct = a.account(t)
	dev2, _, err := AcceptDeviceAdd(tOrg, a.id, a.dev.Email, a.id+"-d2", "android", kp2, newSign, l2, rev1, sas2, addRes.TransferSealed, acct.Bundles)
	if err != nil {
		t.Fatalf("AcceptDeviceAdd(%s): %v", a.id, err)
	}
	sc = VerifySlotChain(tOrg, a.id, acct.Bundles.Identities, acct.Devices, a.slots)
	revRes, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev2, TargetDeviceID: a.id + "-d1", TargetSlotID: "slot-" + a.id + "-d1",
		Cutoffs: []Cutoff{{ChainID: ChainID("device", a.id), Head: acct.Devices.Heads[0], Current: true}},
		Bundles: acct.Bundles, Devices: acct.Devices, Slots: sc, StoredSlots: a.storedSlot,
	})
	if err != nil {
		t.Fatalf("RevokeDevice(%s): %v", a.id, err)
	}
	a.dev = revRes.UpdatedDevice
	a.devs = append(a.devs, roundTripRecord(t, revRes.DeviceRevoke))
	a.slots = append(a.slots, roundTripRecord(t, revRes.SlotRemove))
	a.bundles = append(a.bundles, roundTripRecord(t, revRes.Bundle))
	a.acctKeys[dev2.AccountVer] = dev2.AccountKey
	a.prevKeys = append(a.prevKeys, PreviousKeyRow{Record: roundTripRecord(t, revRes.PreviousKey), Ciphertext: revRes.PreviousKeyBytes})
}

func buildDir(t *testing.T, actors ...*sharingActor) Directory {
	t.Helper()
	d := Directory{}
	for _, a := range actors {
		d[a.id] = a.account(t)
	}
	return d
}

func pinBundles(t *testing.T, owner *sharingActor, bundles ...Record) *PinState {
	t.Helper()
	chains := newMemPinChains()
	var changes []PinChange
	var evs []PinEvidence
	evSeen := map[[32]byte]bool{}
	byKey := map[string][][32]byte{}
	byKeyEv := map[string][][32]byte{}
	for _, b := range bundles {
		aid := string(b.Field("account ID"))
		cid := ChainID("bundle", aid)
		chains.add(cid, b)
		ev := HeadEvidence(cid, b)
		eh := ev.Hash()
		if !evSeen[eh] {
			evSeen[eh] = true
			evs = append(evs, ev)
		}
		k := string(PinKey(PinContact, s2b(aid), encInt(b.FieldInt("identity key version")), b.Field("identity public key")))
		byKey[k] = append(byKey[k], b.Hash())
		byKeyEv[k] = append(byKeyEv[k], eh)
	}
	for k, hs := range byKey {
		val, err := EncodeHashes(hs...)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, PinChange{Key: []byte(k), Op: "set", Value: val, Evidence: byKeyEv[k]})
	}
	p := &PinPayload{Changes: changes, Evidence: evs}
	plain, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}
	_, ph, err := SealPins(owner.dev.AccountKey.PublicKey(), tOrg, owner.id, owner.dev.AccountVer, 1, plain)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := NewRecord(TypePins, tOrg, s2b(owner.id), encInt(1), emptyList, ph[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Sign(owner.dev.devRef(), owner.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	states, refused := FoldPins(tOrg, owner.id, []PinRecord{{Record: rec, Payload: p, Mode: PinFull}}, chains)
	if len(refused) != 0 {
		t.Fatalf("FoldPins refused: %v", refused)
	}
	return states[rec.Hash()]
}

func pinContacts(t *testing.T, actors ...*sharingActor) *PinState {
	t.Helper()
	var bs []Record
	for _, a := range actors {
		bs = append(bs, a.latestBundle(t))
	}
	return pinBundles(t, actors[0], bs...)
}

// TestV2SharingSplitCustodyAndMultiVersionShare tests Sharing step 3 & round 15 Neon M3:
// Alice holds v1-v2 (restored former wraps), Bob holds v3; Bob shares v3 to Carol and Alice
// shares v1-v2 to Carol; Carol verifies and opens v1, v2, and v3. Also proves a Rule 2 share
// by an ended member binds no clean version wrap and does not poison clean v3.
func TestV2SharingSplitCustodyAndMultiVersionShare(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false)
	dir := buildDir(t, adm, alice, bob, carol)
	pins := pinContacts(t, adm, alice, bob, carol)

	gen, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// Roster: add alice, bob (with comparison).
	asn, bsn, csn := alice.safetyNumber(t), bob.safetyNumber(t), carol.safetyNumber(t)
	r1, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t), Compared: true, ComparedSafetyNumber: &asn})
	if err != nil {
		t.Fatal(err)
	}
	rc := VerifyRoster(tOrg, "G", dir, root, []Record{r1})
	r2, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t), Compared: true, ComparedSafetyNumber: &bsn})
	if err != nil {
		t.Fatal(err)
	}
	rosterRecs := []Record{r1, r2}
	rc = VerifyRoster(tOrg, "G", dir, root, rosterRecs)

	// Group key v1 (create) and v2 (rotate) held by Alice & Bob.
	g1, err := PlanGroupCreate(alice.dev, "G", rc, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	groupRecs := []Record{g1.Record}
	gc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	g2, err := PlanGroupRotate(alice.dev, "G", gc, rc, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	groupRecs = append(groupRecs, g2.Record)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)

	// Remove Alice, Bob rotates to v3 (Alice does not hold v3; Bob deletes local v1/v2 to model split custody).
	cutoffs, err := RequiredRosterRemoveCutoffs("G", gc, root.Policy(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r3, err := PlanRosterRemove(RosterRemoveIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, MemberAccount: "alice", Cutoffs: cutoffs})
	if err != nil {
		t.Fatal(err)
	}
	rosterRecs = append(rosterRecs, r3)
	rc = VerifyRoster(tOrg, "G", dir, root, rosterRecs)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	if !gc.Due {
		t.Fatal("group chain must be due after removing Alice")
	}
	g3, err := PlanGroupRotate(bob.dev, "G", gc, rc, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	groupRecs = append(groupRecs, g3.Record)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	if gc.Due {
		t.Fatal("group chain should not be due after Bob rotated to v3")
	}

	// Re-add Alice and add Carol. Adding members must NOT make the clean chain Due!
	r4, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t), Compared: true, ComparedSafetyNumber: &asn})
	if err != nil {
		t.Fatal(err)
	}
	rosterRecs = append(rosterRecs, r4)
	rc = VerifyRoster(tOrg, "G", dir, root, rosterRecs)
	r5, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "carol", MemberBundle: carol.latestBundle(t), Compared: true, ComparedSafetyNumber: &csn})
	if err != nil {
		t.Fatal(err)
	}
	rosterRecs = append(rosterRecs, r5)
	rc = VerifyRoster(tOrg, "G", dir, root, rosterRecs)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	if gc.Due || ChainDueV2(ChainDueIn{Chain: gc, Dir: dir, Pins: pins, SelfAccount: "bob"}) {
		t.Fatal("adding new members must not make a clean chain due for rotation")
	}

	// Carol lacks v1, v2, v3.
	lacks := AccountLacksVersions(gc, "carol", dir["carol"], nil, nil, dir)
	if !slices.Equal(lacks, []uint64{1, 2, 3}) {
		t.Fatalf("carol lacks %v, want [1 2 3]", lacks)
	}

	// Split custody step 1: Bob holds only v3 -> wraps v3 to Carol (v1-v2 remain lacked).
	bobShare, err := PlanGroupShare(GroupShareIn{
		Dev: bob.dev, GroupID: "G", Chain: gc, Roster: rc, Root: root, Dir: dir, Pins: pins,
		HeldKeys:       map[uint64]*KeyPair{3: g3.GroupKey},
		TargetVersions: map[string][]uint64{"carol": lacks},
	})
	if err != nil || bobShare == nil || len(bobShare.Wraps) != 1 || bobShare.Wraps[0].Version != 3 {
		t.Fatalf("bob split share: %+v, err=%v", bobShare, err)
	}
	groupRecs = append(groupRecs, bobShare.Record)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	if len(gc.Refused) != 0 {
		t.Fatalf("bob share refused: %v", gc.Refused)
	}
	carolWraps := []HeldWrap{{Version: 3, Record: bobShare.Wraps[0].Record, Ciphertext: bobShare.Wraps[0].Ciphertext}}
	lacksAfterBob := AccountLacksVersions(gc, "carol", dir["carol"], nil, carolWraps, dir)
	if !slices.Equal(lacksAfterBob, []uint64{1, 2}) {
		t.Fatalf("after Bob's v3 share, carol still lacks %v, want [1 2]", lacksAfterBob)
	}

	// Split custody step 2: Alice holds restored former v1 & v2 -> wraps v1 & v2 to Carol!
	aliceShare, err := PlanGroupShare(GroupShareIn{
		Dev: alice.dev, GroupID: "G", Chain: gc, Roster: rc, Root: root, Dir: dir, Pins: pins,
		HeldKeys:       map[uint64]*KeyPair{1: g1.GroupKey, 2: g2.GroupKey},
		TargetVersions: map[string][]uint64{"carol": lacksAfterBob},
	})
	if err != nil || aliceShare == nil || len(aliceShare.Wraps) != 2 {
		t.Fatalf("alice split share: %+v, err=%v", aliceShare, err)
	}
	groupRecs = append(groupRecs, aliceShare.Record)
	gc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, groupRecs)
	if len(gc.Refused) != 0 {
		t.Fatalf("alice historical share refused: %v", gc.Refused)
	}
	for _, w := range aliceShare.Wraps {
		carolWraps = append(carolWraps, HeldWrap{Version: w.Version, Record: w.Record, Ciphertext: w.Ciphertext})
	}
	if rem := AccountLacksVersions(gc, "carol", dir["carol"], nil, carolWraps, dir); len(rem) != 0 {
		t.Fatalf("carol still lacks %v after split custody completion", rem)
	}
	// Carol opens all three versions and matches their public keys!
	wantKeys := map[uint64]*KeyPair{1: g1.GroupKey, 2: g2.GroupKey, 3: g3.GroupKey}
	for _, hw := range carolWraps {
		kp, untrusted, err := OpenGroupKeyV2(tOrg, "G", gc, dir, carol.acctKeys, hw.Record, hw.Ciphertext)
		if err != nil || untrusted || !bytes.Equal(kp.PublicKey(), wantKeys[hw.Version].PublicKey()) {
			t.Fatalf("carol open v%d: untrusted=%v err=%v", hw.Version, untrusted, err)
		}
	}
}

// TestV2SharingBatchApprovalVsComparedAndAdminSignedPolicy verifies EE7: batch-approved members
// have compared=no and show Unverified=true; only per-member safety-number comparison sets
// compared=yes; non-admin cannot add under admin-signed.
func TestV2SharingBatchApprovalVsComparedAndAdminSignedPolicy(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	dir := buildDir(t, adm, alice, bob)

	gen, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// Non-admin refused under admin-signed.
	if _, err := PlanRosterAdd(RosterAddIn{Dev: alice.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)}); !errors.Is(err, ErrSigner) {
		t.Fatalf("non-admin roster add under admin-signed: got %v, want ErrSigner", err)
	}
	// compared=yes without safety number or with wrong safety number is refused.
	wrongSN := bob.safetyNumber(t)
	if _, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t), Compared: true}); !errors.Is(err, ErrComparisonRequired) {
		t.Fatalf("compared=yes without SN: got %v, want ErrComparisonRequired", err)
	}
	if _, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t), Compared: true, ComparedSafetyNumber: &wrongSN}); !errors.Is(err, ErrComparisonRequired) {
		t.Fatalf("compared=yes with wrong SN: got %v, want ErrComparisonRequired", err)
	}

	// Batch approve Alice (compared=no) and per-member compare Bob (compared=yes).
	r1, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t), Compared: false})
	if err != nil {
		t.Fatal(err)
	}
	if string(r1.Field("compared")) != "no" {
		t.Fatalf("batch approval compared = %q, want no", r1.Field("compared"))
	}
	rc := VerifyRoster(tOrg, "G", dir, root, []Record{r1})
	bsn := bob.safetyNumber(t)
	r2, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t), Compared: true, ComparedSafetyNumber: &bsn})
	if err != nil {
		t.Fatal(err)
	}
	if string(r2.Field("compared")) != "yes" {
		t.Fatalf("compared approval compared = %q, want yes", r2.Field("compared"))
	}
	rc = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2})
	views, err := GroupRosterView(rc, nil, nil, "alice")
	if err != nil || len(views) != 2 {
		t.Fatalf("GroupRosterView: %+v, err=%v", views, err)
	}
	if views[0].AccountID != "alice" || views[0].Compared || !views[0].Unverified {
		t.Fatalf("alice batch view: %+v, want Compared=false Unverified=true", views[0])
	}
	if views[1].AccountID != "bob" || !views[1].Compared || views[1].Unverified {
		t.Fatalf("bob compared view: %+v, want Compared=true Unverified=false", views[1])
	}
}

// TestV2SharingPersonalCalendarAndAdminSignedPause verifies round 13 Gemini M3.1, round 14 Opus
// N5 and round 15 Neon M2: owner signs personal grants (admin refused), personal->group grant
// refused under admin-signed, confirm->admin-signed refused when personal group grants exist,
// and a member seeing admin-signed committed with a live personal group grant pauses org-root-
// dependent signing while still allowing the owner's revoke, clearing the pause once revoked.
func TestV2SharingPersonalCalendarAndAdminSignedPause(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	dir := buildDir(t, adm, alice, bob)

	// Start in confirm; bootstrap G with bob; Alice grants her personal calendar to G.
	genConfirm, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootConfirm := VerifyOrgRoot(tOrg, dir, nil, []Record{genConfirm})

	r1, gr1, err := PlanBootstrapGroupGrant(BootstrapGroupGrantIn{
		Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Root: rootConfirm, Dir: dir,
		GroupID: "G", FirstMember: "bob", FirstMemberBundle: bob.latestBundle(t), Role: "editor",
	})
	if err != nil {
		t.Fatalf("PlanBootstrapGroupGrant: %v", err)
	}
	rosters := map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, rootConfirm, []Record{r1})}
	gc := VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: rootConfirm, Rosters: rosters}, []Record{gr1})
	if len(gc.Refused) != 0 {
		t.Fatalf("confirm personal group grant refused: %v", gc.Refused)
	}

	// Moving confirm -> admin-signed refused while personalGroupGrantsCount > 0 (genesis, policy, re-root).
	cut := []Cutoff{{ChainID: ChainID("grant", "cal-alice"), Head: gr1.Hash(), Current: true}}
	if _, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 1, cut); !errors.Is(err, ErrPersonalGroupGrants) {
		t.Fatalf("genesis admin-signed with count=1: got %v", err)
	}
	if _, err := PlanOrgRootPolicy(adm.dev, rootConfirm, "admin-signed", 1, cut); !errors.Is(err, ErrPersonalGroupGrants) {
		t.Fatalf("policy admin-signed with count=1: got %v", err)
	}
	if _, err := PlanOrgRootReRoot(adm.dev, dir["admin"].Bundles, rootConfirm, "admin-signed", 1, nil, cut); !errors.Is(err, ErrPersonalGroupGrants) {
		t.Fatalf("re-root admin-signed with count=1: got %v", err)
	}

	// Suppose admin-signed commits anyway (server didn't block): member detects live personal group grant & pauses!
	polAdmin, err := PlanOrgRootPolicy(adm.dev, rootConfirm, "admin-signed", 0, cut)
	if err != nil {
		t.Fatal(err)
	}
	rootAdmin := VerifyOrgRoot(tOrg, dir, nil, []Record{genConfirm, polAdmin})
	pause := CheckAdminSignedPause(rootAdmin, map[string]*AuthChain{"cal-alice": gc})
	if !pause.Paused || !slices.Equal(pause.PersonalGroupCalendars, []string{"cal-alice"}) {
		t.Fatalf("expected pause on cal-alice, got %+v", pause)
	}

	// While paused: org-root-dependent roster & grant signing are paused, AND under admin-signed
	// personal->group is refused and admin signing personal calendar is refused.
	if _, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rosters["G"], Root: rootAdmin, Dir: dir, Pause: pause, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)}); !errors.Is(err, ErrAdminSignedPaused) {
		t.Fatalf("paused roster add: got %v, want ErrAdminSignedPaused", err)
	}
	if _, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Root: rootAdmin, Rosters: rosters, TargetKind: "account", TargetID: "bob", Role: "reader"}); !errors.Is(err, ErrSigner) {
		t.Fatalf("admin granting personal calendar: got %v, want ErrSigner", err)
	}
	if _, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Root: rootAdmin, Rosters: rosters, TargetKind: "group", TargetID: "G", Role: "reader", ConfirmedBootstrap: true}); !errors.Is(err, ErrPolicy) {
		t.Fatalf("owner personal->group under admin-signed: got %v, want ErrPolicy", err)
	}
	// Owner's direct account share under admin-signed is accepted!
	directGr, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Root: rootAdmin, Rosters: rosters, Pause: pause, TargetKind: "account", TargetID: "bob", Role: "reader"})
	if err != nil {
		t.Fatalf("owner personal direct share under admin-signed: %v", err)
	}
	if VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: rootAdmin, Rosters: rosters}, []Record{gr1, directGr}).Refused[directGr.Hash()] != nil {
		t.Fatal("owner personal direct share refused by VerifyGrants")
	}

	// Owner's own revoke of the personal group grant STILL succeeds while paused and clears the pause!
	revCut := []Cutoff{{ChainID: ChainID("calendar", "cal-alice"), Head: hashOf("c1"), Current: true}}
	rev, err := PlanGrantRevoke(GrantRevokeIn{
		Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Root: rootAdmin, Rosters: rosters,
		Pause: pause, TargetKind: "group", TargetID: "G", Cutoffs: revCut,
	})
	if err != nil {
		t.Fatalf("owner revoke while paused: %v", err)
	}
	gcAfter := VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: rootAdmin, Rosters: rosters}, []Record{gr1, rev})
	if len(gcAfter.Refused) != 0 {
		t.Fatalf("owner revoke refused: %v", gcAfter.Refused)
	}
	if pause2 := CheckAdminSignedPause(rootAdmin, map[string]*AuthChain{"cal-alice": gcAfter}); pause2.Paused {
		t.Fatalf("pause did not clear after personal group grant revoked: %+v", pause2)
	}
}

// TestV2SharingKeyChangeBlockAndTwoGroupDueRotation verifies EE9(2):
// (a) direct reader identity reset makes calendar due with no rotate_required, editor rotates
// listing reader pending, pre-reset key opens nothing new, second write doesn't rotate again,
// unblocked holder later shares to reader;
// (b) two groups granted one calendar: member of G1 revokes device / resets identity / is removed
// before G1 rotates -> G2's editor rotates calendar listing G1 pending, second write doesn't rotate
// again, after G1 rotates G2's editor shares to G1 rather than rotating.
func TestV2SharingKeyChangeBlockAndTwoGroupDueRotation(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false)
	dave := newSharingActor(t, "dave", false)
	dir := buildDir(t, adm, alice, bob, carol, dave)
	pinsAlice := pinContacts(t, adm, alice, bob, carol, dave)

	// Part A: Personal calendar shared directly with editor Bob and reader Carol.
	gr1, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Owner: "alice", TargetKind: "account", TargetID: "bob", Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Owner: "alice", Dir: dir}, []Record{gr1})
	gr2, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Owner: "alice", Grants: gc, TargetKind: "account", TargetID: "carol", Role: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Owner: "alice", Dir: dir}, []Record{gr1, gr2})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Owner: "alice", Grants: gc, Dir: dir, Pins: pinsAlice})
	if err != nil {
		t.Fatal(err)
	}
	kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir, Authority: gc}, []Record{c1.Record})

	// Reader Carol cannot extend calendar chain.
	if _, err := PlanCalendarRotate(CalendarChainIn{Dev: carol.dev, CalendarID: "C", Owner: "alice", Chain: kc, Grants: gc, Dir: dir, Pins: pinsAlice}); !errors.Is(err, ErrSigner) {
		t.Fatalf("reader rotate: got %v, want ErrSigner", err)
	}
	if _, err := PlanCalendarShare(CalendarShareIn{Dev: carol.dev, CalendarID: "C", Owner: "alice", Chain: kc, Grants: gc, Dir: dir, Pins: pinsAlice, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey}, AccountTargets: map[string][]uint64{"bob": {1}}}); !errors.Is(err, ErrSigner) {
		t.Fatalf("reader share: got %v, want ErrSigner", err)
	}

	// Carol resets identity (EE9(3)); pinsBob observes BOTH Carol's pre-reset and post-reset
	// bundles -> conflicting identity candidates -> key-change block on Carol!
	preResetCarolKey := carol.dev.AccountKey
	carol.resetIdentity(t)
	dir = buildDir(t, adm, alice, bob, carol, dave)
	pinsBob := pinBundles(t, bob, adm.latestBundle(t), alice.latestBundle(t), bob.latestBundle(t), dave.latestBundle(t), carol.bundles[0], carol.bundles[1])
	if !pinsBob.Contact("carol").Blocked {
		t.Fatal("expected key-change block on Carol after identity reset")
	}

	// Without rotate_required ever set, Bob's write check sees C is due!
	dueIn := ChainDueIn{Chain: kc, Dir: dir, Pins: pinsBob, SelfAccount: "bob", Owner: "alice", Authority: gc}
	if _, err := CanWriteCalendar(dueIn); !errors.Is(err, ErrRotationRequired) {
		t.Fatalf("write before rotation after reader reset: got %v, want ErrRotationRequired", err)
	}
	// Bob rotates C -> lists blocked Carol as pending (no wrap for Carol).
	c2, err := PlanCalendarRotate(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Owner: "alice", Chain: kc, Grants: gc, Dir: dir, Pins: pinsBob})
	if err != nil {
		t.Fatalf("bob rotate with blocked carol: %v", err)
	}
	if !slices.Contains(c2.Pending, PendingTarget{Kind: "account", ID: "carol"}) {
		t.Fatalf("expected carol pending, got %+v", c2.Pending)
	}
	for _, w := range c2.Wraps {
		if w.TargetID == "carol" {
			t.Fatal("blocked carol must not receive a wrap in rotate")
		}
	}
	// Carol's pre-reset key cannot open any wrap of v2.
	for _, w := range c2.Wraps {
		if _, err := OpenSeedV2(tOrg, "calendar", "C", 2, "account", "carol", 1, preResetCarolKey, w.Ciphertext); err == nil {
			t.Fatal("pre-reset key opened v2 wrap")
		}
	}
	kc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir, Authority: gc}, []Record{c1.Record, c2.Record})
	if len(kc.Refused) != 0 {
		t.Fatalf("c2 refused: %v", kc.Refused)
	}
	// Second write by Bob does NOT rotate again (pending Carol doesn't re-trigger due)!
	dueIn.Chain = kc
	if ver, err := CanWriteCalendar(dueIn); err != nil || ver != 2 {
		t.Fatalf("second write with pending carol: ver=%d err=%v, want ver=2 nil", ver, err)
	}
	// Unblocked holder Alice (freshly pinning Carol's new identity) later shares v2 to Carol!
	pinsAliceNew := pinContacts(t, adm, alice, bob, carol, dave)
	c3, err := PlanCalendarShare(CalendarShareIn{
		Dev: alice.dev, CalendarID: "C", Owner: "alice", Chain: kc, Grants: gc, Dir: dir, Pins: pinsAliceNew,
		HeldKeys:       map[uint64]*CalendarKey{2: c2.CalendarKey},
		AccountTargets: map[string][]uint64{"carol": {2}},
	})
	if err != nil || c3 == nil || len(c3.Wraps) != 1 || c3.Wraps[0].TargetID != "carol" {
		t.Fatalf("unblocked share to carol: %+v err=%v", c3, err)
	}
	kc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir, Authority: gc}, []Record{c1.Record, c2.Record, c3.Record})
	ck2, _, err := OpenCalendarKeyDirectV2(tOrg, "C", kc, dir, carol.acctKeys, c3.Wraps[0].Record, c3.Wraps[0].Ciphertext)
	if err != nil || !ck2.Matches(c2.CalendarKey.PublicKey()) {
		t.Fatalf("carol open shared v2: %v", err)
	}

	// Part B: Two groups G1 (alice) and G2 (bob, dave) granted non-personal calendar C2.
	// Alice revokes a device (newer account key) before G1 rotates -> G2's editor Bob sees C2 due,
	// rotates C2 listing G1 pending; second write doesn't rotate again; after G1 rotates, Bob shares
	// to G1 rather than rotating!
	gen, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})
	pinsAll := pinContacts(t, adm, alice, bob, carol, dave)

	rg1, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	if err != nil {
		t.Fatal(err)
	}
	rc1 := VerifyRoster(tOrg, "G1", dir, root, []Record{rg1})
	rg2, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	if err != nil {
		t.Fatal(err)
	}
	rc2 := VerifyRoster(tOrg, "G2", dir, root, []Record{rg2})
	rosters := map[string]*AuthChain{"G1": rc1, "G2": rc2}

	gk1, err := PlanGroupCreate(alice.dev, "G1", rc1, root, dir, pinsAll)
	if err != nil {
		t.Fatal(err)
	}
	gk2, err := PlanGroupCreate(bob.dev, "G2", rc2, root, dir, pinsAll)
	if err != nil {
		t.Fatal(err)
	}
	gChains := map[string]*KeyChain{
		"G1": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: rc1}, []Record{gk1.Record}),
		"G2": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: rc2}, []Record{gk2.Record}),
	}

	g2r1, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C2", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc2 := VerifyGrants(tOrg, Grants{Calendar: "C2", Dir: dir, Root: root, Rosters: rosters}, []Record{g2r1})
	g2r2, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C2", Grants: gc2, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G2", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc2 = VerifyGrants(tOrg, Grants{Calendar: "C2", Dir: dir, Root: root, Rosters: rosters}, []Record{g2r1, g2r2})

	cal2v1, err := PlanCalendarCreate(CalendarChainIn{Dev: bob.dev, CalendarID: "C2", Grants: gc2, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pinsAll})
	if err != nil {
		t.Fatal(err)
	}
	cal2Chain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C2", Dir: dir, Authority: gc2, Rosters: rosters}, []Record{cal2v1.Record})

	// Alice revokes device -> account key moves to v2, BEFORE G1 rotates!
	alice.revokeDeviceRotateAccount(t)
	dir = buildDir(t, adm, alice, bob, carol, dave)
	gChains["G1"] = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: rc1}, []Record{gk1.Record})
	cal2Chain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C2", Dir: dir, Authority: gc2, Rosters: rosters}, []Record{cal2v1.Record})

	if _, err := CanWriteCalendar(ChainDueIn{Chain: cal2Chain, Dir: dir, Pins: pinsAll, GroupChains: gChains, SelfAccount: "bob", Authority: gc2, Rosters: rosters}); !errors.Is(err, ErrRotationRequired) {
		t.Fatalf("C2 write before rotation when G1 is due: got %v, want ErrRotationRequired", err)
	}
	// Bob rotates C2 -> lists due G1 as pending!
	cal2v2, err := PlanCalendarRotate(CalendarChainIn{Dev: bob.dev, CalendarID: "C2", Chain: cal2Chain, Grants: gc2, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pinsAll})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cal2v2.Pending, PendingTarget{Kind: "group", ID: "G1"}) {
		t.Fatalf("expected G1 pending in C2 rotate, got %+v", cal2v2.Pending)
	}
	cal2Chain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C2", Dir: dir, Authority: gc2, Rosters: rosters}, []Record{cal2v1.Record, cal2v2.Record})
	// Second write by Bob does NOT rotate again!
	if ver, err := CanWriteCalendar(ChainDueIn{Chain: cal2Chain, Dir: dir, Pins: pinsAll, GroupChains: gChains, SelfAccount: "bob", Authority: gc2, Rosters: rosters}); err != nil || ver != 2 {
		t.Fatalf("second write with pending G1: ver=%d err=%v, want ver=2 nil", ver, err)
	}
	// Now G1 rotates to v2 -> Bob SHARES C2 v2 to G1 rather than rotating C2 again!
	gk1v2, err := PlanGroupRotate(alice.dev, "G1", gChains["G1"], rc1, root, dir, pinsAll)
	if err != nil {
		t.Fatal(err)
	}
	gChains["G1"] = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: rc1}, []Record{gk1.Record, gk1v2.Record})
	if ChainDueV2(ChainDueIn{Chain: cal2Chain, Dir: dir, Pins: pinsAll, GroupChains: gChains, SelfAccount: "bob", Authority: gc2, Rosters: rosters}) {
		t.Fatal("C2 should not be due after pending G1 rotated; Bob should share instead of rotating")
	}
	cal2Share, err := PlanCalendarShare(CalendarShareIn{
		Dev: bob.dev, CalendarID: "C2", Chain: cal2Chain, Grants: gc2, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pinsAll,
		HeldKeys:     map[uint64]*CalendarKey{2: cal2v2.CalendarKey},
		GroupTargets: map[string][]uint64{"G1": {2}},
	})
	if err != nil || cal2Share == nil || len(cal2Share.Wraps) != 1 || cal2Share.Wraps[0].TargetID != "G1" {
		t.Fatalf("bob share to rotated G1: %+v err=%v", cal2Share, err)
	}
	cal2Chain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C2", Dir: dir, Authority: gc2, Rosters: rosters}, []Record{cal2v1.Record, cal2v2.Record, cal2Share.Record})
	ckOpened, _, err := OpenCalendarKeyViaGroupV2(tOrg, "C2", cal2Chain, map[uint64]*KeyPair{2: gk1v2.GroupKey}, dir, cal2Share.Wraps[0].Record, cal2Share.Wraps[0].Ciphertext)
	if err != nil || !ckOpened.Matches(cal2v2.CalendarKey.PublicKey()) {
		t.Fatalf("G1 open shared C2 v2: %v", err)
	}
}

// TestV2SharingBootstrapEmptiedReopenedAndPersonalPending verifies round 5, 6, 7, 15, 16 Neon F2,
// 17 Opus L-3 and 17 Opus M-3: empty roster grant refused, puppet self-add refused, unconfirmed
// bootstrap refused, emptied roster closed to non-admins and reopened by admin, and personal
// calendar granted to G leaves G pending after G empties and is reopened until owner re-grants.
func TestV2SharingBootstrapEmptiedReopenedAndPersonalPending(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	puppet1 := newSharingActor(t, "puppet1", false)
	puppet2 := newSharingActor(t, "puppet2", false)
	x := newSharingActor(t, "x", false)
	dir := buildDir(t, adm, alice, bob, puppet1, puppet2, x)
	pins := pinContacts(t, adm, alice, bob, puppet1, puppet2, x)

	gen, err := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// Grant to group with no roster is refused (round 16 Neon F2).
	if _, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Root: root, Rosters: map[string]*AuthChain{}, TargetKind: "group", TargetID: "G", Role: "editor", ConfirmedBootstrap: true}); err == nil {
		t.Fatal("grant to group with no roster succeeded")
	}
	// Puppet cannot self-add record #1.
	if _, err := PlanRosterAdd(RosterAddIn{Dev: puppet1.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "puppet1", MemberBundle: puppet1.latestBundle(t)}); !errors.Is(err, ErrSigner) {
		t.Fatalf("puppet self-add: got %v, want ErrSigner", err)
	}

	// Alice bootstraps G (with bob) and grants her personal calendar cal-alice to G in one batch.
	r1, gr1, err := PlanBootstrapGroupGrant(BootstrapGroupGrantIn{
		Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Root: root, Dir: dir,
		GroupID: "G", FirstMember: "bob", FirstMemberBundle: bob.latestBundle(t), Role: "editor",
	})
	if err != nil {
		t.Fatalf("bootstrap batch: %v", err)
	}
	rc := VerifyRoster(tOrg, "G", dir, root, []Record{r1})
	rosters := map[string]*AuthChain{"G": rc}
	gc := VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})

	// Unconfirmed bootstrap refused on second calendar.
	if _, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C2", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G", Role: "editor", ConfirmedBootstrap: false}); !errors.Is(err, ErrBootstrapUnconfirmed) {
		t.Fatalf("unconfirmed bootstrap: got %v, want ErrBootstrapUnconfirmed", err)
	}

	// Create G v1 and cal-alice v1 (wrapping to alice + G).
	gk1, err := PlanGroupCreate(bob.dev, "G", rc, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	gChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, []Record{gk1.Record})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Rosters: rosters, GroupChains: map[string]*KeyChain{"G": gChain}, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	calChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-alice", Owner: "alice", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})

	// Bob removes himself -> G empties -> G is closed!
	cut, err := RequiredRosterRemoveCutoffs("G", gChain, root.Policy(), map[string]CalendarCutoffHeads{
		"cal-alice": {CalendarHead: c1.Record.Hash(), HasCalHead: true, GrantHead: gr1.Hash(), HasGrantHead: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := PlanRosterRemove(RosterRemoveIn{Dev: bob.dev, GroupID: "G", Roster: rc, Root: root, MemberAccount: "bob", Cutoffs: cut})
	if err != nil {
		t.Fatal(err)
	}
	rc = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2})
	// Non-admin puppet1 cannot reopen emptied roster G!
	if _, err := PlanRosterAdd(RosterAddIn{Dev: puppet1.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "puppet2", MemberBundle: puppet2.latestBundle(t)}); !errors.Is(err, ErrSigner) {
		t.Fatalf("puppet reopening emptied roster: got %v, want ErrSigner", err)
	}
	// Admin reopens G with X!
	r3, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "x", MemberBundle: x.latestBundle(t)})
	if err != nil {
		t.Fatalf("admin reopen G: %v", err)
	}
	rc = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, r3})
	rosters["G"] = rc
	// X rotates G to v2.
	gChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, []Record{gk1.Record})
	gk2, err := PlanGroupRotate(x.dev, "G", gChain, rc, root, dir, pins)
	if err != nil {
		t.Fatalf("X rotate reopened G: %v", err)
	}
	gChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, []Record{gk1.Record, gk2.Record})

	// Round 17 Opus M-3: G emptied & was reopened after gr1's roster head -> G is PENDING for
	// Alice's personal calendar cal-alice! Alice's rotation gives G NO wrap until Alice re-grants!
	if !GroupGrantPendingForCalendar("alice", r1.Hash(), rc) {
		t.Fatal("reopened G must be pending for personal calendar until owner re-grants")
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	calChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-alice", Owner: "alice", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})
	if !calChain.Due {
		t.Fatal("cal-alice must be due after G emptied and reopened")
	}
	// X (added only after G emptied and reopened, before Alice re-grants) must NOT be accepted on
	// cal-alice's key-version chain naming gr1 (round 17 Opus M-3).
	xCk2, err := NewCalendarKey("cal-alice", 2)
	if err != nil {
		t.Fatal(err)
	}
	gHead2 := gChain.Heads[0]
	xSw, err := makeSeedWrap(x.dev, "calendar", "cal-alice", 2, WrapTarget{Kind: "group", ID: "G", KeyVersion: 2, PublicKey: gk2.GroupKey.PublicKey(), HeadHash: gHead2}, xCk2.seed[:])
	if err != nil {
		t.Fatal(err)
	}
	xPh, _ := EncodeHashes(c1.Record.Hash())
	xHl, _ := encodeHolderList([]holderEntry{{kind: "group", id: "G", head: gHead2[:], pending: false}})
	xWl, _ := encodeWrapList([]SignedWrap{xSw})
	gr1H := gr1.Hash()
	xCalRot, err := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-alice"), encInt(2), encInt(2), xPh,
		s2b("rotate"), xCk2.PublicKey(), xHl, xWl, gr1H[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := xCalRot.Sign(x.dev.devRef(), x.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	kcWithX := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-alice", Owner: "alice", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, xCalRot})
	if _, ok := kcWithX.Accepted[xCalRot.Hash()]; ok {
		t.Fatal("post-reopen member X was accepted on personal calendar key chain before owner re-granted")
	}
	if len(kcWithX.Wraps[xSw.Record.Hash()]) != 0 {
		t.Fatal("post-reopen member X bound wraps on personal calendar key chain before owner re-granted")
	}
	c2, err := PlanCalendarRotate(CalendarChainIn{Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: map[string]*KeyChain{"G": gChain}, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(c2.Pending, PendingTarget{Kind: "group", ID: "G"}) {
		t.Fatalf("expected reopened G pending on personal calendar, got %+v", c2.Pending)
	}
	for _, w := range c2.Wraps {
		if w.TargetKind == "group" && w.TargetID == "G" {
			t.Fatal("reopened G must not receive a wrap of personal calendar before owner re-grants")
		}
	}
	// Once Alice re-grants cal-alice to G naming r3 (with cutoffs for changed roster head), G gets wraps!
	gr2, err := PlanGrant(GrantIn{
		Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: "G", Role: "editor", ConfirmedBootstrap: true,
		Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "cal-alice"), Head: c2.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatalf("owner re-grant after reopen: %v", err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "cal-alice", Owner: "alice", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2})
	if GroupGrantPendingForCalendar("alice", r3.Hash(), rc) {
		t.Fatal("G should no longer be pending after owner re-granted naming r3")
	}
	calChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-alice", Owner: "alice", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, c2.Record})
	c3, err := PlanCalendarShare(CalendarShareIn{
		Dev: alice.dev, CalendarID: "cal-alice", Owner: "alice", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: map[string]*KeyChain{"G": gChain}, Dir: dir, Pins: pins,
		HeldKeys:     map[uint64]*CalendarKey{1: c1.CalendarKey, 2: c2.CalendarKey},
		GroupTargets: map[string][]uint64{"G": {1, 2}},
	})
	if err != nil || c3 == nil || len(c3.Wraps) != 2 {
		t.Fatalf("share to re-granted G: %+v err=%v", c3, err)
	}
}

// TestV2SharingUnreachableFormerWraps verifies round 16 Opus N4: after an EE9(3) reset, Alice's
// former wraps to her pre-reset account key don't reach her new bundle so AccountLacksVersions
// reports them lacked; similarly GroupLacksVersions reports calendar versions wrapped only to old
// group versions that no current member holds.
func TestV2SharingUnreachableFormerWraps(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	dir := buildDir(t, adm, alice, bob)
	pins := pinContacts(t, adm, alice, bob)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})
	r1, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	rc := VerifyRoster(tOrg, "G", dir, root, []Record{r1})
	r2, _ := PlanRosterAdd(RosterAddIn{Dev: bob.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	_ = r2
	r2, err := PlanRosterAdd(RosterAddIn{Dev: alice.dev, GroupID: "G", Roster: rc, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	if err != nil {
		t.Fatal(err)
	}
	rc = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2})
	g1, err := PlanGroupCreate(alice.dev, "G", rc, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	gc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: rc}, []Record{g1.Record})
	var aliceV1Wrap HeldWrap
	for _, w := range g1.Wraps {
		if w.TargetID == "alice" {
			aliceV1Wrap = HeldWrap{Version: 1, Record: w.Record, Ciphertext: w.Ciphertext}
		}
	}
	// Create calendar C granted to G BEFORE alice resets / bob revokes (so G v1 is clean and receives cal v1 wrap).
	gr1, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: map[string]*AuthChain{"G": rc}, TargetKind: "group", TargetID: "G", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	grants := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: map[string]*AuthChain{"G": rc}}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Grants: grants, Rosters: map[string]*AuthChain{"G": rc}, GroupChains: map[string]*KeyChain{"G": gc}, Dir: dir, Pins: pins})
	if err != nil || len(c1.Wraps) != 1 {
		t.Fatalf("PlanCalendarCreate: wraps=%d err=%v", len(c1.Wraps), err)
	}
	calChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: grants, Rosters: map[string]*AuthChain{"G": rc}}, []Record{c1.Record})
	calGWrap := HeldWrap{Version: 1, Record: c1.Wraps[0].Record, Ciphertext: c1.Wraps[0].Ciphertext}

	// Before reset, Alice does NOT lack v1.
	if lacks := AccountLacksVersions(gc, "alice", dir["alice"], nil, []HeldWrap{aliceV1Wrap}, dir); len(lacks) != 0 {
		t.Fatalf("before reset alice lacks %v", lacks)
	}
	// After EE9(3) identity reset (no previous-key row), Alice's old wrap to acct v1 is unreachable -> lacks v1!
	alice.resetIdentity(t)
	dir = buildDir(t, adm, alice, bob)
	if lacks := AccountLacksVersions(gc, "alice", dir["alice"], nil, []HeldWrap{aliceV1Wrap}, dir); !slices.Equal(lacks, []uint64{1}) {
		t.Fatalf("after reset alice lacks %v, want [1]", lacks)
	}
	// Contrast: after device revocation WITH signed previous-key row, Bob's old wrap to acct v1 IS still reachable!
	var bobV1Wrap HeldWrap
	for _, w := range g1.Wraps {
		if w.TargetID == "bob" {
			bobV1Wrap = HeldWrap{Version: 1, Record: w.Record, Ciphertext: w.Ciphertext}
		}
	}
	bob.revokeDeviceRotateAccount(t)
	dir = buildDir(t, adm, alice, bob)
	if lacks := AccountLacksVersions(gc, "bob", dir["bob"], bob.prevKeys, []HeldWrap{bobV1Wrap}, dir); len(lacks) != 0 {
		t.Fatalf("with previous-key chain bob lacks %v, want none", lacks)
	}
	// GroupLacksVersions: calendar v1 wrapped to G v1. With Bob holding reachable G v1: G does NOT lack cal v1.
	if lacks := GroupLacksVersions(calChain, "G", gc, []string{"bob"}, dir, map[string][]PreviousKeyRow{"bob": bob.prevKeys}, map[string][]HeldWrap{"bob": {bobV1Wrap}}, []HeldWrap{calGWrap}); len(lacks) != 0 {
		t.Fatalf("when current member holds G v1, G lacks %v", lacks)
	}
	// When reopened G's sole current member is Alice (whose G v1 wrap is unreachable): G lacks cal v1!
	if lacks := GroupLacksVersions(calChain, "G", gc, []string{"alice"}, dir, nil, map[string][]HeldWrap{"alice": {aliceV1Wrap}}, []HeldWrap{calGWrap}); !slices.Equal(lacks, []uint64{1}) {
		t.Fatalf("when no current member holds reachable G v1, G lacks %v, want [1]", lacks)
	}
}

// TestV2SharingMoveVsHandoverEditorRevokeAndForkResolve verifies EE6, EE17, EE21 & round 12
// Gemini H3:
//   - editor revokes deleted suite group when no manager exists, refused when manager exists;
//   - move calendar grants G2 before revoking G1 (no handover);
//   - deleted-group handover: former editor signs next grant + handover (former reader refused,
//     handover outside EE6 refused), new group's editor finds chain due without rotate_required and
//     rotates cutting off former group;
//   - fork halts writes until resolve naming every fork head.
func TestV2SharingMoveVsHandoverEditorRevokeAndForkResolve(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false) // G1 editor
	bob := newSharingActor(t, "bob", false)     // G2 editor
	carol := newSharingActor(t, "carol", false) // reader / G3
	dir := buildDir(t, adm, alice, bob, carol)
	pins := pinContacts(t, adm, alice, bob, carol)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	rG1, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	rG2, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	rG3, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G3", Root: root, Dir: dir, MemberAccount: "carol", MemberBundle: carol.latestBundle(t)})
	rosters := map[string]*AuthChain{
		"G1": VerifyRoster(tOrg, "G1", dir, root, []Record{rG1}),
		"G2": VerifyRoster(tOrg, "G2", dir, root, []Record{rG2}),
		"G3": VerifyRoster(tOrg, "G3", dir, root, []Record{rG3}),
	}
	gk1, _ := PlanGroupCreate(alice.dev, "G1", rosters["G1"], root, dir, pins)
	gk2, _ := PlanGroupCreate(bob.dev, "G2", rosters["G2"], root, dir, pins)
	gChains := map[string]*KeyChain{
		"G1": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: rosters["G1"]}, []Record{gk1.Record}),
		"G2": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: rosters["G2"]}, []Record{gk2.Record}),
	}

	// Suite-group calendar C with G1 as editor (no manager).
	gr1, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	calChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})

	// Handover outside EE6 (while G1 still holds calendar) is refused!
	if _, err := PlanCalendarHandover(CalendarHandoverIn{Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey}}); !errors.Is(err, ErrHandoverNotAllowed) {
		t.Fatalf("handover while current holder exists: got %v, want ErrHandoverNotAllowed", err)
	}

	// Move C from G1 to G2: grants G2 FIRST, then revokes G1 SECOND (no handover!).
	mvGrant, mvRevoke, err := PlanMoveCalendarGroup(MoveCalendarGroupIn{
		Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, Dir: dir, Pins: pins,
		OldGroupID: "G1", NewGroupID: "G2", NewRole: "editor", ConfirmedBootstrap: true,
		RevokeCutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatalf("PlanMoveCalendarGroup: %v", err)
	}
	if string(mvGrant.Field("action")) != "grant" || string(mvRevoke.Field("action")) != "revoke" || mvRevoke.FieldInt("grant sequence") != mvGrant.FieldInt("grant sequence")+1 {
		t.Fatal("move must grant before revoke")
	}

	// Test editor vs manager revoke rule: if G3 has manager, editor Alice cannot revoke!
	grMgr, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G3", Role: "manager", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gcWithMgr := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, grMgr})
	if _, err := PlanGrantRevoke(GrantRevokeIn{Dev: alice.dev, CalendarID: "C", Grants: gcWithMgr, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}}}); !errors.Is(err, ErrSigner) {
		t.Fatalf("editor revoke when manager exists: got %v, want ErrSigner", err)
	}

	// Without manager, editor Alice CAN revoke deleted suite group G1!
	gr2, err := PlanGrantRevoke(GrantRevokeIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}}})
	if err != nil {
		t.Fatalf("editor revoke without manager: %v", err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2})
	// Former editor Alice grants holderless C to G2 (former non-member Carol is refused!).
	if _, err := PlanGrant(GrantIn{Dev: carol.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G2", Role: "editor", ConfirmedBootstrap: true}); !errors.Is(err, ErrSigner) {
		t.Fatalf("non-former-member grant on holderless calendar: got %v", err)
	}
	gr3, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G2", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatalf("former editor handover grant: %v", err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3})
	// Alice signs handover wrapping v1 to G2 (creates no new version).
	ho, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins,
		HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey},
	})
	if err != nil {
		t.Fatalf("PlanCalendarHandover: %v", err)
	}
	calChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record})
	if len(calChain.Refused) != 0 {
		t.Fatalf("handover refused: %v", calChain.Refused)
	}
	// A second handover after G2 already holds the version is refused!
	if _, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins,
		HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey},
	}); !errors.Is(err, ErrHandoverNotAllowed) {
		t.Fatalf("second handover after current holder took over: got %v", err)
	}
	// G2 opens handed-over v1, sees ChainDueV2 == true (even without rotate_required), and rotates to v2!
	ck1Opened, untrusted, err := OpenCalendarKeyViaGroupV2(tOrg, "C", calChain, map[uint64]*KeyPair{1: gk2.GroupKey}, dir, ho.Wraps[0].Record, ho.Wraps[0].Ciphertext)
	if err != nil || untrusted || !ck1Opened.Matches(c1.CalendarKey.PublicKey()) {
		t.Fatalf("G2 open handed-over v1: untrusted=%v err=%v", untrusted, err)
	}
	if _, err := CanWriteCalendar(ChainDueIn{Chain: calChain, Dir: dir, Pins: pins, GroupChains: gChains, SelfAccount: "bob", Authority: gc, Rosters: rosters}); !errors.Is(err, ErrRotationRequired) {
		t.Fatalf("write before post-handover rotation: got %v, want ErrRotationRequired", err)
	}
	c2, err := PlanCalendarRotate(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatalf("G2 post-handover rotate: %v", err)
	}
	// Former group G1 cannot open v2!
	if _, err := OpenSeedV2(tOrg, "calendar", "C", 2, "group", "G1", 1, gk1.GroupKey, c2.Wraps[0].Ciphertext); err == nil {
		t.Fatal("former group G1 opened post-handover rotated v2")
	}

	// After the honest handover and G2's rotation, move C from G2 to G3 (grant G3, then revoke G2
	// without emptying the grant set). Long-revoked former group G1 must NOT regain handover authority!
	gk3, err := PlanGroupCreate(carol.dev, "G3", rosters["G3"], root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	gChains["G3"] = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G3", Dir: dir, Authority: rosters["G3"]}, []Record{gk3.Record})
	calChainAfterRot := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record, c2.Record})
	gr4, gr5, err := PlanMoveCalendarGroup(MoveCalendarGroupIn{
		Dev: bob.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, Dir: dir, Pins: pins,
		OldGroupID: "G2", NewGroupID: "G3", NewRole: "editor", ConfirmedBootstrap: true,
		RevokeCutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c2.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatalf("move G2->G3: %v", err)
	}
	gcMoved := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3, gr4, gr5})
	if _, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChainAfterRot, Grants: gcMoved, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins,
		HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey, 2: c2.CalendarKey},
	}); !errors.Is(err, ErrHandoverNotAllowed) {
		t.Fatalf("former G1 handover after later G2->G3 move: got %v, want ErrHandoverNotAllowed", err)
	}
	// Even a hand-crafted handover record signed by Alice naming gr5 must be refused by VerifyKeyChain!
	g3Head := gChains["G3"].Heads[0]
	swG3, err := makeSeedWrap(alice.dev, "calendar", "C", 2, WrapTarget{Kind: "group", ID: "G3", KeyVersion: 1, PublicKey: gk3.GroupKey.PublicKey(), HeadHash: g3Head}, c2.CalendarKey.seed[:])
	if err != nil {
		t.Fatal(err)
	}
	ph2, _ := EncodeHashes(c2.Record.Hash())
	hl2, _ := encodeHolderList([]holderEntry{{kind: "group", id: "G3", head: g3Head[:], pending: false}})
	wl2, _ := encodeWrapList([]SignedWrap{swG3})
	gr5Hash := gr5.Hash()
	staleHo, err := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("C"), encInt(4), encInt(2), ph2,
		s2b("handover"), c2.CalendarKey.PublicKey(), hl2, wl2, gr5Hash[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := staleHo.Sign(alice.dev.devRef(), alice.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	kcStaleHo := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gcMoved, Rosters: rosters}, []Record{c1.Record, ho.Record, c2.Record, staleHo})
	if _, ok := kcStaleHo.Accepted[staleHo.Hash()]; ok {
		t.Fatal("VerifyKeyChain accepted stale G1 handover after later G2->G3 move")
	}

	// Fork halt + resolve: server serves two successors of ho (c2 and c2b) -> writes halt until resolve!
	c2b, err := PlanCalendarRotate(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	forked := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record, c2.Record, c2b.Record})
	if len(forked.Heads) != 2 {
		t.Fatalf("expected 2 fork heads, got %d", len(forked.Heads))
	}
	if _, err := CanWriteCalendar(ChainDueIn{Chain: forked, Dir: dir, Pins: pins, GroupChains: gChains, SelfAccount: "bob", Authority: gc, Rosters: rosters}); !errors.Is(err, ErrChainForked) {
		t.Fatalf("forked write check: got %v, want ErrChainForked", err)
	}
	res, err := PlanCalendarResolve(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Chain: forked, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatalf("PlanCalendarResolve: %v", err)
	}
	resolved := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record, c2.Record, c2b.Record, res.Record})
	if len(resolved.Refused) != 0 || len(resolved.Heads) != 1 {
		t.Fatalf("resolve failed: refused=%v heads=%d", resolved.Refused, len(resolved.Heads))
	}
	if ver, err := CanWriteCalendar(ChainDueIn{Chain: resolved, Dir: dir, Pins: pins, GroupChains: gChains, SelfAccount: "bob", Authority: gc, Rosters: rosters}); err != nil || ver != 3 {
		t.Fatalf("post-resolve write: ver=%d err=%v, want ver=3 nil", ver, err)
	}
}

// TestV2SharingSignerRemovedStillDue verifies EE9(2): when a signer of the head's version is
// removed (or downgraded to reader), even if pending/absent from holders, the chain is due.
func TestV2SharingSignerRemovedStillDue(t *testing.T) {
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	dir := buildDir(t, alice, bob)
	pins := pinContacts(t, alice, bob)

	gr1, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Owner: "alice", TargetKind: "account", TargetID: "bob", Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Owner: "alice", Dir: dir}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Owner: "alice", Grants: gc, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir, Authority: gc}, []Record{c1.Record})
	// Bob rotates to v2.
	c2, err := PlanCalendarRotate(CalendarChainIn{Dev: bob.dev, CalendarID: "C", Owner: "alice", Chain: kc, Grants: gc, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	// Alice downgrades Bob from editor to reader (Bob is still a holder, so holder-coverage alone
	// wouldn't fire, but Bob's signer authority for rotate IS gone -> EE9(2) makes v2 due!).
	gr2, err := PlanGrant(GrantIn{
		Dev: alice.dev, CalendarID: "C", Owner: "alice", Grants: gc, TargetKind: "account", TargetID: "bob", Role: "reader",
		Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c2.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Owner: "alice", Dir: dir}, []Record{gr1, gr2})
	kc = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir, Authority: gc}, []Record{c1.Record, c2.Record})
	if !kc.Due {
		t.Fatal("downgrading the version's signer from editor to reader must make the chain due (EE9(2))")
	}
}

// TestV2SharingConfirmTwoGroupsIsolationReplayAndPuppet verifies:
//   - under confirm with G1 & G2 granted C, a G1 reader cannot sign a G2 roster record and G2
//     members distribute no group key under one;
//   - replayed old add after remove produces no wrap;
//   - a puppet bootstrapping G via its own personal calendar (or an admin-signed record #1 not
//     reaching gr1's named head h) leaves G pending on C and gives P2 no authority on C (round 5,
//     round 16 Neon F2, round 17 Opus L-3).
func TestV2SharingConfirmTwoGroupsIsolationReplayAndPuppet(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false) // reader in G1 only
	p1 := newSharingActor(t, "p1", false)
	p2 := newSharingActor(t, "p2", false)
	dir := buildDir(t, adm, alice, bob, carol, p1, p2)
	pins := pinContacts(t, adm, alice, bob, carol, p1, p2)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	rG1, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "carol", MemberBundle: carol.latestBundle(t)})
	rG2, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	_ = VerifyRoster(tOrg, "G1", dir, root, []Record{rG1})
	rc2 := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2})

	// Reader in G1 only cannot sign a roster record for G2.
	if _, err := PlanRosterAdd(RosterAddIn{Dev: carol.dev, GroupID: "G2", Roster: rc2, Root: root, Dir: dir, MemberAccount: "p1", MemberBundle: p1.latestBundle(t)}); !errors.Is(err, ErrSigner) {
		t.Fatalf("G1 reader signing G2 roster: got %v, want ErrSigner", err)
	}
	// Even if Carol manually forges a G2 roster add, VerifyRoster refuses it and Bob wraps nothing to p1.
	ph, _ := EncodeHashes(rG2.Hash())
	p1bh := p1.latestBundle(t).Hash()
	forgedAdd, _ := NewRecord(TypeRoster, tOrg, s2b("G2"), encInt(2), ph, s2b("add"), s2b("p1"), p1bh[:], s2b("no"), emptyList, emptyList)
	_ = forgedAdd.Sign(carol.dev.devRef(), carol.dev.DeviceSign)
	rc2WithForge := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2, forgedAdd})
	if rc2WithForge.Refused[forgedAdd.Hash()] == nil {
		t.Fatal("forged G1-reader roster add on G2 was accepted")
	}
	gk2, err := PlanGroupCreate(bob.dev, "G2", rc2WithForge, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range gk2.Wraps {
		if w.TargetID == "p1" {
			t.Fatal("G2 member wrapped group key to target of forged roster add")
		}
	}

	// Replayed old add after remove produces no wrap.
	rG2AddP1, _ := PlanRosterAdd(RosterAddIn{Dev: bob.dev, GroupID: "G2", Roster: rc2, Root: root, Dir: dir, MemberAccount: "p1", MemberBundle: p1.latestBundle(t)})
	rc2 = VerifyRoster(tOrg, "G2", dir, root, []Record{rG2, rG2AddP1})
	g2c := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: rc2}, []Record{gk2.Record})
	cut, _ := RequiredRosterRemoveCutoffs("G2", g2c, root.Policy(), nil)
	rG2RemP1, err := PlanRosterRemove(RosterRemoveIn{Dev: bob.dev, GroupID: "G2", Roster: rc2, Root: root, MemberAccount: "p1", Cutoffs: cut})
	if err != nil {
		t.Fatal(err)
	}
	// Replay rG2AddP1 alongside rG2RemP1 (still seq 2): VerifyRoster head is rG2RemP1 without p1.
	rc2After := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2, rG2AddP1, rG2RemP1, rG2AddP1})
	g2c = VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: rc2After}, []Record{gk2.Record})
	gk2v2, err := PlanGroupRotate(bob.dev, "G2", g2c, rc2After, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range gk2v2.Wraps {
		if w.TargetID == "p1" {
			t.Fatal("replayed add after remove produced a wrap")
		}
	}

	// Puppet P1 grants its own personal calendar to G_puppet and signs G_puppet's record #1 for P2;
	// manager's calendar C has a grant to G_puppet naming an unreached head h (even if admin-signed
	// record #1 doesn't reach h, round 17 Opus L-3): G_puppet is pending for C and P2 gets no wrap!
	rPuppet, _, err := PlanBootstrapGroupGrant(BootstrapGroupGrantIn{
		Dev: p1.dev, CalendarID: "cal-p1", Owner: "p1", Root: root, Dir: dir,
		GroupID: "Gp", FirstMember: "p2", FirstMemberBundle: p2.latestBundle(t), Role: "editor",
	})
	if err != nil {
		t.Fatal(err)
	}
	rcPuppet := VerifyRoster(tOrg, "Gp", dir, root, []Record{rPuppet})
	otherHead := hashOf("unreached-roster-head")
	if !GroupGrantPendingForCalendar("", otherHead, rcPuppet) {
		t.Fatal("group whose roster does not reach grant's named head must be pending")
	}
	// Even an admin-signed record #1 that does not reach otherHead leaves Gp pending (round 17 Opus L-3).
	rAdm1, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "Gp", Root: root, Dir: dir, MemberAccount: "p2", MemberBundle: p2.latestBundle(t)})
	rcAdm := VerifyRoster(tOrg, "Gp", dir, root, []Record{rAdm1})
	if !GroupGrantPendingForCalendar("", otherHead, rcAdm) {
		t.Fatal("admin-signed record #1 not reaching grant's named head must also leave group pending")
	}
	// Construct a served grant gr1 naming otherHead on C; VerifyGrants refuses P2's grant gr2 on C!
	gr1, _ := NewRecord(TypeGrant, tOrg, s2b("C-mgr"), encInt(1), emptyList, s2b("grant"), s2b("group"), s2b("Gp"), s2b("manager"), otherHead[:], emptyList, emptyList)
	_ = gr1.Sign(adm.dev.devRef(), adm.dev.DeviceSign)
	phGr1, _ := EncodeHashes(gr1.Hash())
	gr2ByP2, _ := NewRecord(TypeGrant, tOrg, s2b("C-mgr"), encInt(2), phGr1, s2b("grant"), s2b("account"), s2b("p2"), s2b("manager"), nil, emptyList, emptyList)
	_ = gr2ByP2.Sign(p2.dev.devRef(), p2.dev.DeviceSign)
	gcMgr := VerifyGrants(tOrg, Grants{Calendar: "C-mgr", Dir: dir, Root: root, Rosters: map[string]*AuthChain{"Gp": rcPuppet}}, []Record{gr1, gr2ByP2})
	if gcMgr.Refused[gr2ByP2.Hash()] == nil {
		t.Fatal("P2 grant via unreached group roster head was accepted")
	}
}

// TestV2SharingHandoverCutoffsSharedWithAndTamperedKey verifies round 12 Gemini H3 (honest
// handover before roster-ending cutoffs still verifies after signer leaves; removed member cannot
// sign a new handover after cutoffs), Rule 2 share safety, CalendarSharedWith, and tampered
// public-key detection.
func TestV2SharingHandoverCutoffsSharedWithAndTamperedKey(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false)
	dir := buildDir(t, adm, alice, bob, carol)
	pins := pinContacts(t, adm, alice, bob, carol)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	rG1a, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	rc1 := VerifyRoster(tOrg, "G1", dir, root, []Record{rG1a})
	rG1b, _ := PlanRosterAdd(RosterAddIn{Dev: alice.dev, GroupID: "G1", Roster: rc1, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	rc1 = VerifyRoster(tOrg, "G1", dir, root, []Record{rG1a, rG1b})
	rG2, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "carol", MemberBundle: carol.latestBundle(t)})
	rc2 := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2})
	rosters := map[string]*AuthChain{"G1": rc1, "G2": rc2}

	gk1, _ := PlanGroupCreate(alice.dev, "G1", rc1, root, dir, pins)
	gk2, _ := PlanGroupCreate(carol.dev, "G2", rc2, root, dir, pins)
	gChains := map[string]*KeyChain{
		"G1": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: rc1}, []Record{gk1.Record}),
		"G2": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: rc2}, []Record{gk2.Record}),
	}

	gr1, _ := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Role: "editor", ConfirmedBootstrap: true})
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	c1, _ := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	calChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})

	// Revoke G1, Alice (before leaving G1) grants to G2 and signs handover.
	gr2, _ := PlanGrantRevoke(GrantRevokeIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}}})
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2})
	gr3, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G2", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3})
	ho, err := PlanCalendarHandover(CalendarHandoverIn{Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey}})
	if err != nil {
		t.Fatal(err)
	}

	// Now Bob removes Alice from G1 with cutoffs naming gr3 and ho (AFTER the honest handover).
	cutAfter, _ := RequiredRosterRemoveCutoffs("G1", gChains["G1"], root.Policy(), map[string]CalendarCutoffHeads{
		"C": {CalendarHead: ho.Record.Hash(), HasCalHead: true, GrantHead: gr3.Hash(), HasGrantHead: true},
	})
	rG1Rem, err := PlanRosterRemove(RosterRemoveIn{Dev: bob.dev, GroupID: "G1", Roster: rc1, Root: root, MemberAccount: "alice", Cutoffs: cutAfter})
	if err != nil {
		t.Fatal(err)
	}
	rostersAfter := map[string]*AuthChain{"G1": VerifyRoster(tOrg, "G1", dir, root, []Record{rG1a, rG1b, rG1Rem}), "G2": rc2}
	// Honest grant gr3 and handover ho BEFORE cutoffs STILL verify for a joiner after Alice leaves!
	gcAfter := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rostersAfter}, []Record{gr1, gr2, gr3})
	if len(gcAfter.Refused) != 0 || gcAfter.Narrowed[gr3.Hash()] {
		t.Fatalf("honest grant before cutoffs failed after signer left: refused=%v narrowed=%v", gcAfter.Refused, gcAfter.Narrowed)
	}
	kcAfter := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gcAfter, Rosters: rostersAfter}, []Record{c1.Record, ho.Record})
	if len(kcAfter.Refused) != 0 || kcAfter.Untrusted[1] {
		t.Fatalf("honest handover before cutoffs failed after signer left: refused=%v untrusted=%v", kcAfter.Refused, kcAfter.Untrusted)
	}

	// Conversely, if Bob removed Alice BEFORE gr3/ho (cutoffs naming gr2 and c1), Alice's post-
	// cutoff grant gr3 is narrowed (void addition) and handover ho is Rule 2 / cannot confer clean trust!
	cutBefore, _ := RequiredRosterRemoveCutoffs("G1", gChains["G1"], root.Policy(), map[string]CalendarCutoffHeads{
		"C": {CalendarHead: c1.Record.Hash(), HasCalHead: true, GrantHead: gr2.Hash(), HasGrantHead: true},
	})
	rG1RemEarly, _ := PlanRosterRemove(RosterRemoveIn{Dev: bob.dev, GroupID: "G1", Roster: rc1, Root: root, MemberAccount: "alice", Cutoffs: cutBefore})
	rostersEarly := map[string]*AuthChain{"G1": VerifyRoster(tOrg, "G1", dir, root, []Record{rG1a, rG1b, rG1RemEarly}), "G2": rc2}
	gcEarly := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rostersEarly}, []Record{gr1, gr2, gr3})
	if st, _ := gcEarly.State(); st[grantKey("group", "G2")] != "" {
		t.Fatal("removed former member's post-cutoff handover grant added G2")
	}

	// CalendarSharedWith derives holders from verified signed chains.
	sw, err := CalendarSharedWith("", gcAfter, kcAfter, rostersAfter, gChains, pins, "carol")
	if err != nil || len(sw) != 1 || sw[0].Kind != "group" || sw[0].ID != "G2" || sw[0].Role != "editor" {
		t.Fatalf("CalendarSharedWith: %+v err=%v", sw, err)
	}

	// Tampered public key detection: modifying kcAfter.Versions[1] causes OpenCalendarKeyViaGroupV2 to fail.
	tampered := *kcAfter
	tampered.Versions = map[uint64][]byte{1: bytes.Repeat([]byte{0x42}, len(c1.CalendarKey.PublicKey()))}
	if _, _, err := OpenCalendarKeyViaGroupV2(tOrg, "C", &tampered, map[uint64]*KeyPair{1: gk2.GroupKey}, dir, ho.Wraps[0].Record, ho.Wraps[0].Ciphertext); !errors.Is(err, ErrOpen) {
		t.Fatalf("tampered public key: got %v, want ErrOpen", err)
	}
}

func TestV2SharingForkedAuthorityMarksDue(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false)
	dir := buildDir(t, adm, alice, bob, carol)
	pins := pinContacts(t, adm, alice, bob, carol)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "confirm", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// Shared calendar C with Alice (manager) and Bob (manager).
	gr1, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, TargetKind: "account", TargetID: "alice", Role: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	gc1 := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root}, []Record{gr1})
	gr2, err := PlanGrant(GrantIn{Dev: alice.dev, CalendarID: "C", Grants: gc1, Root: root, TargetKind: "account", TargetID: "bob", Role: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	gc2 := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root}, []Record{gr1, gr2})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc2, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}

	// Fork the grant chain: Alice revokes Bob while Admin concurrently grants Carol off the same parent gr2.
	grRevBob, err := PlanGrantRevoke(GrantRevokeIn{
		Dev: alice.dev, CalendarID: "C", Grants: gc2, Root: root,
		TargetKind: "account", TargetID: "bob",
		Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	grSibling, err := PlanGrant(GrantIn{
		Dev: alice.dev, CalendarID: "C", Grants: gc2, Root: root,
		TargetKind: "account", TargetID: "carol", Role: "reader",
	})
	if err != nil {
		t.Fatal(err)
	}
	gcForked := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root}, []Record{gr1, gr2, grRevBob, grSibling})
	if len(gcForked.Heads) != 2 {
		t.Fatalf("expected 2 grant fork heads, got %d (refused=%v)", len(gcForked.Heads), gcForked.Refused)
	}

	kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gcForked}, []Record{c1.Record})
	if !kc.Due {
		t.Fatal("VerifyKeyChain did not mark calendar due when grant authority chain is forked")
	}
	if _, err := CanWriteCalendar(ChainDueIn{Chain: kc, Dir: dir, Pins: pins, SelfAccount: "alice", Authority: gcForked}); !errors.Is(err, ErrRotationRequired) {
		t.Fatalf("CanWriteCalendar with forked grant chain: got %v, want ErrRotationRequired", err)
	}
	// Even if a caller passes a non-due KeyChain with a forked Authority, ChainDueV2 must return true.
	kcClean := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc2}, []Record{c1.Record})
	if kcClean.Due {
		t.Fatal("clean calendar chain unexpectedly marked due before fork")
	}
	if !ChainDueV2(ChainDueIn{Chain: kcClean, Dir: dir, Pins: pins, SelfAccount: "alice", Authority: gcForked}) {
		t.Fatal("ChainDueV2 did not return true when Authority is forked")
	}
}

func TestV2SharingReAddedGroupMemberFullStandingOnPostReAddGrant(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	dir := buildDir(t, adm, alice, bob)
	pins := pinContacts(t, adm, alice, bob)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// Alice and Bob in G; Alice removed, then re-added with the same bundle (identical memberRoute).
	r1, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	ro := VerifyRoster(tOrg, "G", dir, root, []Record{r1})
	r2, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: ro, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	ro = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2})
	gk1, _ := PlanGroupCreate(alice.dev, "G", ro, root, dir, pins)

	r3, _ := PlanRosterRemove(RosterRemoveIn{Dev: adm.dev, GroupID: "G", Roster: ro, Root: root, MemberAccount: "alice", Cutoffs: []Cutoff{{ChainID: ChainID("group", "G"), Head: gk1.Record.Hash(), Current: true}}})
	ro = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, r3})
	r4, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G", Roster: ro, Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	ro = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, r3, r4})
	rosters := map[string]*AuthChain{"G": ro}
	gChains := map[string]*KeyChain{"G": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: ro}, []Record{gk1.Record})}

	// Calendar C granted to G naming post-re-add roster head r4: Alice signs C create with FULL standing (not narrowed/untrusted)!
	gr1, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G", Role: "manager", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})
	if len(kc.Refused) != 0 || kc.Untrusted[1] || kc.Due {
		t.Fatalf("re-added group member calendar create on post-re-add grant: refused=%v untrusted=%v due=%v", kc.Refused, kc.Untrusted[1], kc.Due)
	}

	// Negative test: remove Alice from G2 with cutoffs, add Carol (NEVER re-adding Alice), grant C2
	// to G2 naming both the removal record rRem AND the later roster head rAddC. Alice MUST NOT get
	// full standing on C2's grant chain or key-version chain!
	carol := newSharingActor(t, "carol", false)
	dir = buildDir(t, adm, alice, bob, carol)
	pins = pinContacts(t, adm, alice, bob, carol)
	rG2a, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	ro2 := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2a})
	rG2b, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Roster: ro2, Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	ro2 = VerifyRoster(tOrg, "G2", dir, root, []Record{rG2a, rG2b})
	gk2, _ := PlanGroupCreate(bob.dev, "G2", ro2, root, dir, pins)
	rG2Rem, _ := PlanRosterRemove(RosterRemoveIn{Dev: adm.dev, GroupID: "G2", Roster: ro2, Root: root, MemberAccount: "alice", Cutoffs: []Cutoff{{ChainID: ChainID("group", "G2"), Head: gk2.Record.Hash(), Current: true}}})
	ro2AtRem := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2a, rG2b, rG2Rem})
	rG2c, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Roster: ro2AtRem, Root: root, Dir: dir, MemberAccount: "carol", MemberBundle: carol.latestBundle(t)})
	ro2After := VerifyRoster(tOrg, "G2", dir, root, []Record{rG2a, rG2b, rG2Rem, rG2c})
	g2Chain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: ro2After}, []Record{gk2.Record})

	for _, tc := range []struct {
		name string
		ro   *AuthChain
	}{
		{"grant_at_removal_record", ro2AtRem},
		{"grant_after_removal_no_readd", ro2After},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := map[string]*AuthChain{"G2": tc.ro}
			gs := map[string]*KeyChain{"G2": g2Chain}
			grC2, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C2", Root: root, Rosters: rs, TargetKind: "group", TargetID: "G2", Role: "manager", ConfirmedBootstrap: true})
			if err != nil {
				t.Fatal(err)
			}
			gcC2 := VerifyGrants(tOrg, Grants{Calendar: "C2", Dir: dir, Root: root, Rosters: rs}, []Record{grC2})
			c2Bob, err := PlanCalendarCreate(CalendarChainIn{Dev: bob.dev, CalendarID: "C2", Grants: gcC2, Rosters: rs, GroupChains: gs, Dir: dir, Pins: pins})
			if err != nil {
				t.Fatal(err)
			}
			// Removed Alice attempts to sign a rotate on C2: must NOT be accepted cleanly at full standing!
			aCk2, _ := NewCalendarKey("C2", 2)
			g2H := g2Chain.Heads[0]
			swA, err := makeSeedWrap(alice.dev, "calendar", "C2", 2, WrapTarget{Kind: "group", ID: "G2", KeyVersion: 1, PublicKey: gk2.GroupKey.PublicKey(), HeadHash: g2H}, aCk2.seed[:])
			if err != nil {
				t.Fatal(err)
			}
			phA, _ := EncodeHashes(c2Bob.Record.Hash())
			hlA, _ := encodeHolderList([]holderEntry{{kind: "group", id: "G2", head: g2H[:], pending: false}})
			wlA, _ := encodeWrapList([]SignedWrap{swA})
			grC2H := grC2.Hash()
			aRot, err := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("C2"), encInt(2), encInt(2), phA,
				s2b("rotate"), aCk2.PublicKey(), hlA, wlA, grC2H[:], nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := aRot.Sign(alice.dev.devRef(), alice.dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
			kcC2 := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C2", Dir: dir, Authority: gcC2, Rosters: rs}, []Record{c2Bob.Record, aRot})
			if _, acc := kcC2.Accepted[aRot.Hash()]; acc && !kcC2.Untrusted[2] {
				t.Fatalf("removed (non-re-added) member Alice got clean full standing on C2 key chain")
			}
		})
	}
}

func TestV2SharingHandoverPersistsAcrossMultipleAdditiveGrants(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	bob := newSharingActor(t, "bob", false)
	carol := newSharingActor(t, "carol", false)
	dir := buildDir(t, adm, alice, bob, carol)
	pins := pinContacts(t, adm, alice, bob, carol)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// G1 = {alice}, G2 = {bob}.
	r1a, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	ro1 := VerifyRoster(tOrg, "G1", dir, root, []Record{r1a})
	gk1, _ := PlanGroupCreate(alice.dev, "G1", ro1, root, dir, pins)

	r2a, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G2", Root: root, Dir: dir, MemberAccount: "bob", MemberBundle: bob.latestBundle(t)})
	ro2 := VerifyRoster(tOrg, "G2", dir, root, []Record{r2a})
	gk2, _ := PlanGroupCreate(bob.dev, "G2", ro2, root, dir, pins)

	rosters := map[string]*AuthChain{"G1": ro1, "G2": ro2}
	gChains := map[string]*KeyChain{
		"G1": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: ro1}, []Record{gk1.Record}),
		"G2": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G2", Dir: dir, Authority: ro2}, []Record{gk2.Record}),
	}

	// Grant C to G1, create calendar key v1.
	gr1, _ := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Role: "editor", ConfirmedBootstrap: true})
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	calChain := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record})

	// Revoke sole group G1 (calendar becomes holderless), then add TWO grants (G2 + carol)
	// before former-group member Alice signs the EE6 handover.
	gr2, err := PlanGrantRevoke(GrantRevokeIn{
		Dev: adm.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: "G1",
		Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2})

	gr3, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G2", Role: "editor", ConfirmedBootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3})

	gr4, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "account", TargetID: "carol", Role: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3, gr4})

	// Handover must succeed across both additive grants and wrap v1 to both G2 and carol.
	ho, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains,
		Dir: dir, Pins: pins, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey},
	})
	if err != nil {
		t.Fatalf("PlanCalendarHandover after two additive grants: %v", err)
	}
	if len(ho.Wraps) != 2 {
		t.Fatalf("expected wraps to both G2 and carol, got %d", len(ho.Wraps))
	}
	gotTargets := map[string]bool{}
	for _, w := range ho.Wraps {
		gotTargets[w.TargetKind+":"+w.TargetID] = true
	}
	if !gotTargets["group:G2"] || !gotTargets["account:carol"] {
		t.Fatalf("handover wrap targets = %v, want group:G2 and account:carol", gotTargets)
	}
	calChain = VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record})
	if _, ok := calChain.Accepted[ho.Record.Hash()]; !ok || len(calChain.Refused) != 0 {
		t.Fatalf("VerifyKeyChain handover after two additive grants: accepted=%v refused=%v", ok, calChain.Refused)
	}
	if !calChain.Due {
		t.Fatal("handover must leave calendar due until a new holder rotates")
	}

	// Once the key-chain head has current holders (G2 + carol), a second handover by G1 is refused
	// by both PlanCalendarHandover and VerifyKeyChain.
	if _, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains,
		Dir: dir, Pins: pins, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey},
	}); !errors.Is(err, ErrHandoverNotAllowed) {
		t.Fatalf("second handover while current holders exist: got %v, want ErrHandoverNotAllowed", err)
	}
	phDup, _ := EncodeHashes(ho.Record.Hash())
	gr4H := gr4.Hash()
	dupHO, err := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("C"), encInt(3), encInt(1), phDup,
		s2b("handover"), c1.CalendarKey.PublicKey(), ho.Record.Field("holder list"), ho.Record.Field("wrap list"), gr4H[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dupHO.Sign(alice.dev.devRef(), alice.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	calChainDup := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}, []Record{c1.Record, ho.Record, dupHO})
	if _, ok := calChainDup.Refused[dupHO.Hash()]; !ok {
		t.Fatal("second handover signed by former group while current holders exist must be refused")
	}
}

// A Rule 2 share binds no wraps of the clean head version, so its self-declared holders must
// never block a legitimate EE6 handover (Security P2 on #297).
func TestV2SharingHandoverIgnoresRule2ShareHolders(t *testing.T) {
	adm := newSharingActor(t, "admin", true)
	alice := newSharingActor(t, "alice", false)
	dave := newSharingActor(t, "dave", false)
	carol := newSharingActor(t, "carol", false)
	dir := buildDir(t, adm, alice, dave, carol)
	pins := pinContacts(t, adm, alice, dave, carol)

	gen, _ := PlanOrgRootGenesis(adm.dev, dir["admin"].Bundles, "admin-signed", 0, nil)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{gen})

	// G1 = {alice, dave}.
	r1a, _ := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Root: root, Dir: dir, MemberAccount: "alice", MemberBundle: alice.latestBundle(t)})
	ro1 := VerifyRoster(tOrg, "G1", dir, root, []Record{r1a})
	r1b, err := PlanRosterAdd(RosterAddIn{Dev: adm.dev, GroupID: "G1", Roster: ro1, Root: root, Dir: dir, MemberAccount: "dave", MemberBundle: dave.latestBundle(t)})
	if err != nil {
		t.Fatal(err)
	}
	ro1 = VerifyRoster(tOrg, "G1", dir, root, []Record{r1a, r1b})
	gk1, err := PlanGroupCreate(alice.dev, "G1", ro1, root, dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	rosters := map[string]*AuthChain{"G1": ro1}
	gChains := map[string]*KeyChain{
		"G1": VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G1", Dir: dir, Authority: ro1}, []Record{gk1.Record}),
	}

	gr1, _ := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Root: root, Rosters: rosters, TargetKind: "group", TargetID: "G1", Role: "editor", ConfirmedBootstrap: true})
	gc := VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1})
	c1, err := PlanCalendarCreate(CalendarChainIn{Dev: alice.dev, CalendarID: "C", Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: pins})
	if err != nil {
		t.Fatal(err)
	}

	// Revoke G1 (holderless), grant carol.
	gr2, err := PlanGrantRevoke(GrantRevokeIn{
		Dev: adm.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: "G1",
		Cutoffs: []Cutoff{{ChainID: ChainID("calendar", "C"), Head: c1.Record.Hash(), Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2})
	gr3, err := PlanGrant(GrantIn{Dev: adm.dev, CalendarID: "C", Grants: gc, Root: root, Rosters: rosters, TargetKind: "account", TargetID: "carol", Role: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	gc = VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}, []Record{gr1, gr2, gr3})

	// Dave names the old grant head (G1's route ended past the cutoff: Rule 2) and lists carol
	// as a non-pending holder without wrapping anything.
	cb := carol.latestBundle(t).Hash()
	hl, err := encodeHolderList([]holderEntry{{kind: "account", id: "carol", head: cb[:]}})
	if err != nil {
		t.Fatal(err)
	}
	wl, err := encodeWrapList(nil)
	if err != nil {
		t.Fatal(err)
	}
	ph, _ := EncodeHashes(c1.Record.Hash())
	gr1H := gr1.Hash()
	share, err := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("C"), encInt(2), encInt(1), ph,
		s2b("share"), c1.CalendarKey.PublicKey(), hl, wl, gr1H[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := share.Sign(dave.dev.devRef(), dave.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	calIn := KeyChainIn{Scope: "calendar", ID: "C", Dir: dir, Authority: gc, Rosters: rosters}
	calChain := VerifyKeyChain(tOrg, calIn, []Record{c1.Record, share})
	if _, ok := calChain.Accepted[share.Hash()]; !ok || len(calChain.Heads) != 1 || calChain.Heads[0] != share.Hash() {
		t.Fatalf("Rule 2 share must be accepted as the head: refused=%v", calChain.Refused)
	}

	ho, err := PlanCalendarHandover(CalendarHandoverIn{
		Dev: alice.dev, CalendarID: "C", Chain: calChain, Grants: gc, Rosters: rosters, GroupChains: gChains,
		Dir: dir, Pins: pins, HeldKeys: map[uint64]*CalendarKey{1: c1.CalendarKey},
	})
	if err != nil {
		t.Fatalf("PlanCalendarHandover over a Rule 2 share: %v", err)
	}
	calChain = VerifyKeyChain(tOrg, calIn, []Record{c1.Record, share, ho.Record})
	if _, ok := calChain.Accepted[ho.Record.Hash()]; !ok {
		t.Fatalf("VerifyKeyChain handover over a Rule 2 share: refused=%v", calChain.Refused)
	}
	bound := 0
	for _, w := range ho.Wraps {
		for _, b := range calChain.Wraps[[32]byte(sum(w.Ciphertext))] {
			if b.Wrapper == "alice" && b.TargetID == "carol" && b.Version == 1 {
				bound++
			}
		}
	}
	if bound != 1 {
		t.Fatalf("handover wrap to carol must bind once, got %d", bound)
	}
}
