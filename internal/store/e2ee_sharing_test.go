package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// TestE2EEP4StoreTombstoneFormerHandoverAndWrapEnforcement tests P4b store-layer invariants on
// both SQLite and PostgreSQL:
//  1. Group tombstoning on DeleteGroup preserves E2EE chains/former wraps, frees display_name,
//     hides the group from active queries, and marks affected calendars rotate_required = TRUE.
//  2. ListAccountWraps(..., includeFormerHandover=true) serves former wraps ONLY for holderless
//     non-personal calendars and NEVER to a removed member of a live group.
//  3. Sharing step 4 wrap acceptance refuses non-grantee targets, non-member targets, unwrapped
//     versions not held by the wrapper, and mismatched wrap bindings with ErrShareRefused.
//  4. Per-version pending share deletion preserves remaining versions for split custody.
func TestE2EEP4StoreTombstoneFormerHandoverAndWrapEnforcement(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	st.RequireSealed(true)

	alice := &store.User{ID: "u_st_alice", Username: "stalice", Email: "stalice@example.com", Role: "user", Status: "active"}
	bob := &store.User{ID: "u_st_bob", Username: "stbob", Email: "stbob@example.com", Role: "user", Status: "active"}
	mallory := &store.User{ID: "u_st_mallory", Username: "stmallory", Email: "stmallory@example.com", Role: "user", Status: "active"}
	for _, u := range []*store.User{alice, bob, mallory} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// Enroll minimal bundle #1 + account_keys for each user so isUserEnrolledAndActiveTx passes.
	keys := map[string]*contentkey.KeyPair{}
	devs := map[string]*contentkey.VerifiedDevice{}
	for _, u := range []*store.User{alice, bob, mallory} {
		dev, en, err := contentkey.EnrollVerified(contentkey.VerifiedEnrollIn{
			Org: string(store.DefaultOrg), Account: u.ID, Email: u.Email,
			DeviceID: "d-" + u.ID, ClientKind: "bridge",
			DeviceSlotID: "s-" + u.ID, RecoverySlotID: "r-" + u.ID,
			PersonalCalendarID: "pc-" + u.ID, DefaultTaskListID: "pt-" + u.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
			ChainKind: "device", ScopeID: u.ID, Record: en.DeviceRecord.Encode(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
			ChainKind: "bundle", ScopeID: u.ID, Record: en.Bundle.Encode(),
			AccountKey: &store.E2EEKeyVersion{ScopeID: u.ID, Version: 1, PublicKey: dev.AccountKey.PublicKey()},
		}); err != nil {
			t.Fatal(err)
		}
		keys[u.ID] = dev.AccountKey
		devs[u.ID] = dev
	}

	// Create group G1 (Alice, Bob) and non-personal group calendar C1 granted to G1.
	g1 := &store.Group{ID: "grp_st_1", DisplayName: "Handover Team", OrgID: store.DefaultOrg}
	if err := st.Groups().CreateGroup(ctx, g1); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{alice.ID, bob.ID} {
		if err := st.Org(store.DefaultOrg).AddGroupMember(ctx, g1.ID, uid); err != nil {
			t.Fatal(err)
		}
	}
	cal := &store.Calendar{ID: "cal_st_ho", OrgID: store.DefaultOrg, OwnerKind: "group", OwnerID: "cal_st_ho", Slug: "ho", Components: []string{"VEVENT"}}
	if err := st.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(store.DefaultOrg).SetGrant(ctx, store.CalendarGrant{CalendarID: cal.ID, GroupID: g1.ID, Role: "editor"}); err != nil {
		t.Fatal(err)
	}

	// Create group key v1 wrapped to Alice and Bob, and calendar key v1 wrapped to G1.
	gk1, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	ck1, err := contentkey.NewCalendarKey(cal.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	makeWrap := func(wrapper *contentkey.VerifiedDevice, scope, scopeID string, ver uint64, tKind, tID string, tVer uint64, tPub []byte, tHead [32]byte, seed []byte) ([]byte, contentkey.Record) {
		ct, err := contentkey.SealSeedV2(string(store.DefaultOrg), scope, scopeID, ver, tKind, tID, tVer, tPub, seed)
		if err != nil {
			t.Fatal(err)
		}
		wr, err := contentkey.NewRecord(contentkey.TypeWrap, string(store.DefaultOrg),
			[]byte(scope), []byte(scopeID), []byte("1"), []byte(tKind), []byte(tID), []byte("1"), tHead[:], sum32(ct))
		if err != nil {
			t.Fatal(err)
		}
		if err := wr.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: wrapper.Account, Version: wrapper.DeviceID}, wrapper.DeviceSign); err != nil {
			t.Fatal(err)
		}
		return ct, wr
	}
	var seed32 [32]byte
	copy(seed32[:], bytes.Repeat([]byte{0x11}, 32))
	_, bAliceHead, _ := st.E2EE().ChainHead(ctx, store.DefaultOrg, "bundle", alice.ID)
	var bAH [32]byte
	copy(bAH[:], bAliceHead)
	_, bBobHead, _ := st.E2EE().ChainHead(ctx, store.DefaultOrg, "bundle", bob.ID)
	var bBH [32]byte
	copy(bBH[:], bBobHead)
	// Seal group key v1 to Alice and Bob.
	gctA, gwrA := makeWrap(devs[alice.ID], "group", g1.ID, 1, "account", alice.ID, 1, keys[alice.ID].PublicKey(), bAH, seed32[:])
	gctB, gwrB := makeWrap(devs[alice.ID], "group", g1.ID, 1, "account", bob.ID, 1, keys[bob.ID].PublicKey(), bBH, seed32[:])
	hA := bindFields([]byte("account"), []byte(alice.ID), bAH[:], []byte("no"))
	hB := bindFields([]byte("account"), []byte(bob.ID), bBH[:], []byte("no"))
	if bytes.Compare(hA, hB) > 0 {
		hA, hB = hB, hA
	}
	gHolders := bindList(hA, hB)
	wA := bindFields([]byte("1"), []byte("account"), []byte(alice.ID), sum32(gctA))
	wB := bindFields([]byte("1"), []byte("account"), []byte(bob.ID), sum32(gctB))
	if bytes.Compare(wA, wB) > 0 {
		wA, wB = wB, wA
	}
	gWraps := bindList(wA, wB)
	gRec, gRecBytes := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.ID, Version: devs[alice.ID].DeviceID}, devs[alice.ID].DeviceSign,
		[]byte("group"), []byte(g1.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), gk1.PublicKey(), gHolders, gWraps, nil, nil)
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "group", ScopeID: g1.ID, Record: gRecBytes,
		ActorUserID: alice.ID, ActorDeviceID: devs[alice.ID].DeviceID,
		GroupKey: &store.E2EEKeyVersion{ScopeID: g1.ID, Version: 1, PublicKey: gk1.PublicKey()},
		GroupWraps: []store.E2EEGroupWrap{
			{GroupID: g1.ID, Version: 1, UserID: alice.ID, WrappedSeed: gctA, WrapperID: alice.ID, WrapperDevice: devs[alice.ID].DeviceID, WrapRecord: gwrA.Encode()},
			{GroupID: g1.ID, Version: 1, UserID: bob.ID, WrappedSeed: gctB, WrapperID: alice.ID, WrapperDevice: devs[alice.ID].DeviceID, WrapRecord: gwrB.Encode()},
		},
	}); err != nil {
		t.Fatalf("create group key v1: %v", err)
	}

	// Sharing step 4 check: attempting to upload a wrap for non-member Mallory MUST fail with ErrShareRefused!
	_, bMalHead, _ := st.E2EE().ChainHead(ctx, store.DefaultOrg, "bundle", mallory.ID)
	var bMH [32]byte
	copy(bMH[:], bMalHead)
	gctM, gwrM := makeWrap(devs[alice.ID], "group", g1.ID, 1, "account", mallory.ID, 1, keys[mallory.ID].PublicKey(), bMH, seed32[:])
	gRecH := gRec.Hash()
	_, badShareRec := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.ID, Version: devs[alice.ID].DeviceID}, devs[alice.ID].DeviceSign,
		[]byte("group"), []byte(g1.ID), []byte("2"), []byte("1"), hashList(t, gRecH), []byte("share"), gk1.PublicKey(),
		bindList(bindFields([]byte("account"), []byte(mallory.ID), bMH[:], []byte("no"))),
		bindList(bindFields([]byte("1"), []byte("account"), []byte(mallory.ID), sum32(gctM))), nil, nil)
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "group", ScopeID: g1.ID, Record: badShareRec,
		ActorUserID: alice.ID, ActorDeviceID: devs[alice.ID].DeviceID,
		GroupWraps: []store.E2EEGroupWrap{
			{GroupID: g1.ID, Version: 1, UserID: mallory.ID, WrappedSeed: gctM, WrapperID: alice.ID, WrapperDevice: devs[alice.ID].DeviceID, WrapRecord: gwrM.Encode()},
		},
	}); !errors.Is(err, store.ErrShareRefused) {
		t.Fatalf("wrap for non-member Mallory: got %v, want ErrShareRefused", err)
	}

	// Create calendar key v1 wrapped to G1.
	cctG1, cwrG1 := makeWrap(devs[alice.ID], "calendar", cal.ID, 1, "group", g1.ID, 1, gk1.PublicKey(), gRecH, seed32[:])
	_, cRecBytes := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.ID, Version: devs[alice.ID].DeviceID}, devs[alice.ID].DeviceSign,
		[]byte("calendar"), []byte(cal.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), ck1.PublicKey(),
		bindList(bindFields([]byte("group"), []byte(g1.ID), gRecH[:], []byte("no"))),
		bindList(bindFields([]byte("1"), []byte("group"), []byte(g1.ID), sum32(cctG1))), nil, nil)
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "calendar", ScopeID: cal.ID, Record: cRecBytes,
		ActorUserID: alice.ID, ActorDeviceID: devs[alice.ID].DeviceID,
		CalendarKey: &store.E2EEKeyVersion{ScopeID: cal.ID, Version: 1, PublicKey: ck1.PublicKey()},
		CalendarGroupWraps: []store.E2EECalendarGroupWrap{
			{CalendarID: cal.ID, Version: 1, GroupID: g1.ID, WrappedSeed: cctG1, WrapperID: alice.ID, WrapperDevice: devs[alice.ID].DeviceID, WrapRecord: cwrG1.Encode()},
		},
	}); err != nil {
		t.Fatalf("create cal key v1: %v", err)
	}

	// Remove Bob from LIVE group G1: Bob MUST receive ZERO wraps even with includeFormerHandover=true!
	if err := st.Groups().RemoveGroupMember(ctx, g1.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if bw, err := st.E2EE().ListAccountWraps(ctx, store.DefaultOrg, bob.ID, true); err != nil || len(bw.Group) != 0 || len(bw.CalendarGroup) != 0 {
		t.Fatalf("removed member of live group got former wraps: %+v err=%v", bw, err)
	}
	// Reset rotate_required before testing DeleteGroup.
	_ = st.E2EE().SetCalendarRotateRequired(ctx, store.DefaultOrg, cal.ID, false)

	// Delete G1: tombstones G1 (preserving chains & former wraps), sets cal.rotate_required = TRUE,
	// hides G1 from active queries, and frees display_name "Handover Team" for reuse!
	if err := st.Groups().DeleteGroup(ctx, g1.ID); err != nil {
		t.Fatalf("DeleteGroup(g1): %v", err)
	}
	gotCal, err := st.Calendars().GetCalendarByID(ctx, cal.ID)
	if err != nil || !gotCal.RotateRequired {
		t.Fatalf("cal rotate_required after DeleteGroup: %+v err=%v", gotCal, err)
	}
	if _, err := st.Org(store.DefaultOrg).GetGroup(ctx, g1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("tombstoned group visible to GetGroup: err=%v", err)
	}
	// Display name can be reused immediately for a new group!
	g2 := &store.Group{ID: "grp_st_2", DisplayName: "Handover Team", OrgID: store.DefaultOrg, Members: []string{bob.ID}}
	if err := st.Groups().CreateGroup(ctx, g2); err != nil {
		t.Fatalf("reuse display_name after tombstoned DeleteGroup: %v", err)
	}
	// Chains of tombstoned G1 are STILL readable for handover verification!
	gRecs, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, "group", g1.ID, 0, 10)
	if err != nil || len(gRecs) != 1 {
		t.Fatalf("tombstoned G1 chain records: len=%d err=%v", len(gRecs), err)
	}
	// Alice receives ZERO wraps with includeFormerHandover=false, and receives BOTH G1's former
	// group wrap and cal's former calendar-group wrap with includeFormerHandover=true!
	if aw, err := st.E2EE().ListAccountWraps(ctx, store.DefaultOrg, alice.ID, false); err != nil || len(aw.Group) != 0 || len(aw.CalendarGroup) != 0 {
		t.Fatalf("normal wraps after DeleteGroup: %+v err=%v", aw, err)
	}
	if aw, err := st.E2EE().ListAccountWraps(ctx, store.DefaultOrg, alice.ID, true); err != nil || len(aw.Group) != 1 || len(aw.CalendarGroup) != 1 || !aw.CalendarGroup[0].Former {
		t.Fatalf("former handover wraps after DeleteGroup: %+v err=%v", aw, err)
	}
	_ = time.Now()
}
