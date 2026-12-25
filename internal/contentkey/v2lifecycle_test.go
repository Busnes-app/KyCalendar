package contentkey

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

type memPinChains struct {
	verified map[string]map[[32]byte]bool
}

func newMemPinChains() *memPinChains {
	return &memPinChains{verified: map[string]map[[32]byte]bool{}}
}

func (m *memPinChains) add(chainID []byte, recs ...Record) {
	k := string(chainID)
	if m.verified[k] == nil {
		m.verified[k] = map[[32]byte]bool{}
	}
	for _, r := range recs {
		m.verified[k][r.Hash()] = true
	}
}

func (m *memPinChains) Verified(chainID []byte, r Record) bool {
	return m.verified[string(chainID)][r.Hash()]
}

func (m *memPinChains) IsAncestor([]byte, [32]byte, [32]byte) bool { return false }

func roundTripRecord(t *testing.T, r Record) Record {
	t.Helper()
	got, err := DecodeRecord(r.Encode())
	if err != nil {
		t.Fatalf("DecodeRecord(%s): %v", r.Type, err)
	}
	if got.Hash() != r.Hash() {
		t.Fatalf("round-trip hash mismatch for %s", r.Type)
	}
	return got
}

func TestV2LifecycleEnrollVerifiedAndOrgAdmin(t *testing.T) {
	prf := bytes.Repeat([]byte{0x7a}, 32)
	dev, res, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a1", ClientKind: "bridge",
		DeviceSlotID: "slot-a1", RecoverySlotID: "slot-rec",
		PasskeySlotID: "slot-pk", PasskeyPRF: prf,
		PersonalCalendarID: "cal-personal", DefaultTaskListID: "cal-tasks",
	})
	if err != nil {
		t.Fatalf("EnrollVerified: %v", err)
	}
	if res.DeviceRecord == nil || len(res.IdentityWrap) == 0 || len(res.InboxWrap) == 0 {
		t.Fatal("missing verified enrollment artifacts")
	}
	if res.PersonalCalendar == nil || res.DefaultTaskList == nil || res.OrgRootGenesis != nil {
		t.Fatal("unexpected calendar/org-root presence on regular verified enrollment")
	}
	if _, err := ParseRecoveryCode(res.RecoveryCode); err != nil {
		t.Fatalf("recovery code doesn't parse: %v", err)
	}

	// Verify every record through DecodeRecord and the chain verifiers.
	b := roundTripRecord(t, res.Bundle)
	dr := roundTripRecord(t, *res.DeviceRecord)
	var slotRecs []Record
	for _, sl := range res.Slots {
		slotRecs = append(slotRecs, roundTripRecord(t, sl.Descriptor))
		roundTripRecord(t, sl.AccountWrap)
	}
	bc := VerifyBundles(tOrg, "alice", []Record{b})
	if len(bc.Refused) != 0 || len(bc.Heads) != 1 {
		t.Fatalf("VerifyBundles: refused=%v heads=%d", bc.Refused, len(bc.Heads))
	}
	dc := VerifyDeviceChain(tOrg, "alice", bc.Identities, []Record{dr})
	if len(dc.Refused) != 0 || len(dc.Devices) != 1 {
		t.Fatalf("VerifyDeviceChain: refused=%v devices=%d", dc.Refused, len(dc.Devices))
	}
	sc := VerifySlotChain(tOrg, "alice", bc.Identities, dc, slotRecs)
	if len(sc.Refused) != 0 || len(sc.Slots) != 3 {
		t.Fatalf("VerifySlotChain: refused=%v slots=%d", sc.Refused, len(sc.Slots))
	}
	acct := &Account{Bundles: bc, Devices: dc}

	// Open every slot (device, recovery, passkey), identity key and inbox key.
	for _, sl := range res.Slots {
		var kp *KeyPair
		switch SlotKind(sl.Slot.Kind) {
		case SlotDevice:
			kp = dev.DeviceXWing
		case SlotRecovery:
			kp, err = OpenSlotV2(tOrg, "alice", sl.Slot.ID, SlotRecovery, res.RecoverySecret, sl.Wrapped)
		case SlotPasskey:
			kp, err = OpenSlotV2(tOrg, "alice", sl.Slot.ID, SlotPasskey, prf, sl.Wrapped)
		default:
			t.Fatalf("unexpected slot kind %q", sl.Slot.Kind)
		}
		if err != nil {
			t.Fatalf("open slot %s: %v", sl.Slot.ID, err)
		}
		openedAcct, err := OpenAccountFromSlotV2(tOrg, "alice", kp, SlotKind(sl.Slot.Kind), sl.Slot.ID, sl.AccountWrap, sl.AccountWrapBytes, true, acct)
		if err != nil || !bytes.Equal(openedAcct.PublicKey(), dev.AccountKey.PublicKey()) {
			t.Fatalf("OpenAccountFromSlotV2(%s): %v", sl.Slot.ID, err)
		}
	}
	openedID, err := OpenIdentityKeyV2(tOrg, "alice", "a1", "bridge", dev.DeviceXWing, 1, res.IdentityWrap)
	if err != nil || !bytes.Equal(openedID.Public().Bytes(), dev.IdentitySign.Public().Bytes()) {
		t.Fatalf("OpenIdentityKeyV2: %v", err)
	}
	openedInbox, err := OpenInboxKeyV2(tOrg, "alice", 1, 1, dev.AccountKey, res.InboxWrap, acct)
	if err != nil || !bytes.Equal(openedInbox.PublicKey(), dev.InboxKey.PublicKey()) {
		t.Fatalf("OpenInboxKeyV2: %v", err)
	}

	// Personal calendar and default task list chains + wraps verify cleanly.
	dir := Directory{"alice": acct}
	for _, cal := range []*EnrollCalendar{res.PersonalCalendar, res.DefaultTaskList} {
		cr := roundTripRecord(t, cal.CreateRecord)
		wr := roundTripRecord(t, cal.SelfWrapRecord)
		kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: cal.CalendarID, Owner: "alice", Dir: dir}, []Record{cr})
		if len(kc.Refused) != 0 || kc.Due {
			t.Fatalf("VerifyKeyChain(%s): refused=%v due=%v", cal.CalendarID, kc.Refused, kc.Due)
		}
		if untrusted, err := VerifyWrap(wr, cal.SelfWrapBytes, kc, dir); err != nil || untrusted {
			t.Fatalf("VerifyWrap(%s): untrusted=%v err=%v", cal.CalendarID, untrusted, err)
		}
		seed, err := OpenSeedV2(tOrg, "calendar", cal.CalendarID, 1, "account", "alice", 1, dev.AccountKey, cal.SelfWrapBytes)
		if err != nil || !bytes.Equal(seed, cal.Key.seed[:]) {
			t.Fatalf("OpenSeedV2(%s): %v", cal.CalendarID, err)
		}
	}

	// Initial pins record verifies through VerifyPinChain: pins "no root" and default calendar.
	pr := roundTripRecord(t, res.PinsRecord)
	pinStates, pinRef := VerifyPinChain(tOrg, "alice", acct, []Record{pr}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev.AccountKey, 1, res.PinsSealed)
	}, newMemPinChains())
	if len(pinRef) != 0 || len(pinStates) != 1 {
		t.Fatalf("VerifyPinChain: refused=%v states=%d", pinRef, len(pinStates))
	}
	st := pinStates[pr.Hash()]
	if defCal, ok := st.DefaultCalendar("alice"); !ok || defCal != "cal-personal" {
		t.Fatalf("DefaultCalendar: got %q, %v", defCal, ok)
	}
	if ot := st.Org(tOrg); ot.Policy != "confirm" || ot.Blocked {
		t.Fatalf("no-root org trust: %+v", ot)
	}

	// Safety: E2EE mode refuses legacy passphrase/password/server-opened slot kinds everywhere.
	for _, badKind := range []SlotKind{"passphrase", "password", "apppass", "session", "transition"} {
		if _, _, err := SealSlotV2(tOrg, "alice", "s-bad", badKind, prf); err == nil {
			t.Errorf("SealSlotV2 accepted non-hosted kind %q", badKind)
		}
		if _, err := OpenSlotV2(tOrg, "alice", "s-bad", badKind, prf, []byte("x")); err == nil {
			t.Errorf("OpenSlotV2 accepted non-hosted kind %q", badKind)
		}
		if _, err := SealAccountToSlotV2(tOrg, "alice", "s-bad", badKind, dev.DeviceXWing.PublicKey(), 1, dev.AccountKey); err == nil {
			t.Errorf("SealAccountToSlotV2 accepted non-hosted kind %q", badKind)
		}
	}
	// Safety: identity key is never sealed to passkey/recovery/web.
	for _, badClient := range []string{"", "web", "passkey", "recovery", "unverified"} {
		if _, err := SealIdentityKeyV2(tOrg, "alice", "a1", badClient, dev.DeviceXWing.PublicKey(), 1, dev.IdentitySign); err == nil {
			t.Errorf("SealIdentityKeyV2 accepted client kind %q", badClient)
		}
	}
	// Safety: an account key opened from any slot whose public key differs from the signed bundle's is refused (P2 L1516-1517).
	wrongAcct, _ := NewKeyPair()
	wrongWrap, err := SealAccountToSlotV2(tOrg, "alice", "slot-a1", SlotDevice, dev.DeviceXWing.PublicKey(), 1, wrongAcct)
	if err != nil {
		t.Fatal(err)
	}
	wrongAW, err := makeAccountWrapRec(tOrg, "alice", "slot-a1", dev.DeviceXWing.PublicKey(), 1, wrongWrap, dev.devRef(), dev.DeviceSign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenAccountFromSlotV2(tOrg, "alice", dev.DeviceXWing, SlotDevice, "slot-a1", wrongAW, wrongWrap, true, acct); err == nil {
		t.Fatal("OpenAccountFromSlotV2 accepted an account key differing from the signed bundle")
	}
	// Pre-open signature check runs before HPKE decryption (unsigned device wrap fails with ErrSignature, not ErrOpen).
	unsignedDevAW, _ := NewRecord(TypeAccountWrap, tOrg, s2b("alice"), s2b("slot-a1"), dev.DeviceXWing.PublicKey(), encInt(1), sum([]byte("bogus-ct")))
	if _, err := OpenAccountFromSlotV2(tOrg, "alice", dev.DeviceXWing, SlotDevice, "slot-a1", unsignedDevAW, []byte("bogus-ct"), true, acct); !errors.Is(err, ErrSignature) {
		t.Fatalf("unsigned device wrap with bogus ciphertext: got %v, want ErrSignature", err)
	}
	// VerifyAccountWrap refuses a v2 account-wrap signed by the real enrollment identity key (only v1 enrollment allows SignerIdentity).
	v2IDAW, _ := makeAccountWrapRec(tOrg, "alice", "slot-a1", dev.DeviceXWing.PublicKey(), 2, wrongWrap, dev.idRef(), dev.IdentitySign)
	if err := VerifyAccountWrap(v2IDAW, wrongWrap, "device", true, acct, nil); !errors.Is(err, ErrSigner) {
		t.Fatalf("identity-signed v2 account-wrap: got %v, want ErrSigner", err)
	}
	// VerifyAccountWrap refuses a device-signed wrap when acct.Devices belongs to another account (even with a colliding device ID).
	otherDev, otherRes, _ := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "other", Email: "other@example.com",
		DeviceID: "a1", ClientKind: "bridge", DeviceSlotID: "so1", RecoverySlotID: "sorec",
		PersonalCalendarID: "co1", DefaultTaskListID: "co2",
	})
	otherBC := VerifyBundles(tOrg, "other", []Record{otherRes.Bundle})
	otherDC := VerifyDeviceChain(tOrg, "other", otherBC.Identities, []Record{*otherRes.DeviceRecord})
	otherDC.Known["a1"] = Device{ID: "a1", Kind: "bridge", XWing: dev.DeviceXWing.PublicKey(), Signing: dev.DeviceSign.Public().Bytes()}
	if err := VerifyAccountWrap(res.Slots[0].AccountWrap, res.Slots[0].AccountWrapBytes, "device", true, &Account{Bundles: otherBC, Devices: otherDC}, nil); !errors.Is(err, ErrSigner) {
		t.Fatalf("cross-account device account-wrap: got %v, want ErrSigner", err)
	}
	_ = otherDev
	// Safety: inbox key differing from the signed bundle's is refused.
	wrongInbox, _ := NewKeyPair()
	wrongInboxWrap, _ := SealInboxKeyV2(tOrg, "alice", 1, 1, dev.AccountKey.PublicKey(), wrongInbox)
	if _, err := OpenInboxKeyV2(tOrg, "alice", 1, 1, dev.AccountKey, wrongInboxWrap, acct); err == nil {
		t.Fatal("OpenInboxKeyV2 accepted an inbox key differing from the signed bundle")
	}

	// First org admin enrollment: holds no calendars and signs org-root genesis (EE22).
	adminDev, adminRes, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "admin", Email: "admin@example.com",
		DeviceID: "ad1", ClientKind: "android",
		DeviceSlotID: "slot-ad1", RecoverySlotID: "slot-adrec",
		IsOrgAdmin: true, FirstOrgAdmin: true, OrgRootPolicy: "admin-signed",
	})
	if err != nil {
		t.Fatalf("EnrollVerified(FirstOrgAdmin): %v", err)
	}
	if adminRes.PersonalCalendar != nil || adminRes.DefaultTaskList != nil || adminRes.OrgRootGenesis == nil {
		t.Fatal("org admin must hold no calendars and sign org-root genesis")
	}
	adminBC := VerifyBundles(tOrg, "admin", []Record{adminRes.Bundle})
	adminDC := VerifyDeviceChain(tOrg, "admin", adminBC.Identities, []Record{*adminRes.DeviceRecord})
	adminAcct := &Account{Bundles: adminBC, Devices: adminDC}
	orgRoot := VerifyOrgRoot(tOrg, Directory{"admin": adminAcct}, nil, []Record{*adminRes.OrgRootGenesis})
	if len(orgRoot.Refused) != 0 || len(orgRoot.Heads) != 1 || orgRoot.Policy() != "admin-signed" {
		t.Fatalf("VerifyOrgRoot: refused=%v heads=%d policy=%q", orgRoot.Refused, len(orgRoot.Heads), orgRoot.Policy())
	}
	chains := newMemPinChains()
	chains.add(ChainID("org-root", tOrg), *adminRes.OrgRootGenesis)
	adminPinStates, adminPinRef := VerifyPinChain(tOrg, "admin", adminAcct, []Record{adminRes.PinsRecord}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, adminDev.AccountKey, 1, adminRes.PinsSealed)
	}, chains)
	if len(adminPinRef) != 0 {
		t.Fatalf("admin VerifyPinChain refused: %v", adminPinRef)
	}
	if ot := adminPinStates[adminRes.PinsRecord.Hash()].Org(tOrg); ot.Policy != "admin-signed" || ot.Blocked || len(ot.Active) == 0 {
		t.Fatalf("admin org pin: %+v", ot)
	}
	// FirstOrgAdmin with invalid policy or without IsOrgAdmin is refused with ErrLifecycle.
	if _, _, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "a", Email: "a@e", DeviceID: "d", ClientKind: "bridge",
		DeviceSlotID: "sd", RecoverySlotID: "sr", IsOrgAdmin: true, FirstOrgAdmin: true, OrgRootPolicy: "server-roster",
	}); !errors.Is(err, ErrLifecycle) {
		t.Fatalf("accepted non-existent share policy server-roster: got %v, want ErrLifecycle", err)
	}
	if _, _, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "a", Email: "a@e", DeviceID: "d", ClientKind: "bridge",
		DeviceSlotID: "sd", RecoverySlotID: "sr", IsOrgAdmin: false, FirstOrgAdmin: true, OrgRootPolicy: "admin-signed",
		PersonalCalendarID: "c1", DefaultTaskListID: "c2",
	}); err == nil {
		t.Fatal("accepted FirstOrgAdmin without IsOrgAdmin")
	}
}

func TestV2LifecycleEnrollWebAndUnverifiedSession(t *testing.T) {
	prf := bytes.Repeat([]byte{0x55}, 32)
	ws, res, err := EnrollWeb(WebEnrollIn{
		Org: tOrg, Account: "webuser", Email: "web@example.com",
		RecoverySlotID: "slot-rec", PasskeySlotID: "slot-pk", PasskeyPRF: prf,
		PersonalCalendarID: "cal-web", DefaultTaskListID: "cal-web-tasks",
	})
	if err != nil {
		t.Fatalf("EnrollWeb: %v", err)
	}
	if res.DeviceRecord != nil || res.IdentityWrap != nil {
		t.Fatal("web enrollment must create no device record and seal no identity key")
	}
	if len(res.Bundle.Field("device chain head hash")) != 0 {
		t.Fatal("web enrollment bundle must have empty device chain head hash")
	}
	if ws.AccountKey == nil || ws.InboxKey == nil {
		t.Fatal("web session missing account or inbox key")
	}

	b := roundTripRecord(t, res.Bundle)
	var slotRecs []Record
	for _, sl := range res.Slots {
		slotRecs = append(slotRecs, roundTripRecord(t, sl.Descriptor))
		roundTripRecord(t, sl.AccountWrap)
	}
	bc := VerifyBundles(tOrg, "webuser", []Record{b})
	dc := VerifyDeviceChain(tOrg, "webuser", bc.Identities, nil)
	sc := VerifySlotChain(tOrg, "webuser", bc.Identities, dc, slotRecs)
	if len(bc.Refused) != 0 || len(sc.Refused) != 0 || len(sc.Slots) != 2 {
		t.Fatalf("web enrollment chains: bcRef=%v scRef=%v slots=%d", bc.Refused, sc.Refused, len(sc.Slots))
	}
	acct := &Account{Bundles: bc, Devices: dc}
	dir := Directory{"webuser": acct}

	// Enrollment identity-signed personal calendar + wrap + pins verify cleanly.
	kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-web", Owner: "webuser", Dir: dir}, []Record{res.PersonalCalendar.CreateRecord})
	if len(kc.Refused) != 0 {
		t.Fatalf("web personal calendar refused: %v", kc.Refused)
	}
	if untrusted, err := VerifyWrap(res.PersonalCalendar.SelfWrapRecord, res.PersonalCalendar.SelfWrapBytes, kc, dir); err != nil || untrusted {
		t.Fatalf("web self-wrap: untrusted=%v err=%v", untrusted, err)
	}
	pinStates, pinRef := VerifyPinChain(tOrg, "webuser", acct, []Record{res.PinsRecord}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, ws.AccountKey, 1, res.PinsSealed)
	}, newMemPinChains())
	if len(pinRef) != 0 || len(pinStates) != 1 {
		t.Fatalf("web pins refused: %v", pinRef)
	}

	// VerifyAccountWrap accepts identity-signed v1 enrollment wrap, refuses v2 identity-signed wrap and cross-account device wrap.
	recSlot := res.Slots[0]
	if err := VerifyAccountWrap(recSlot.AccountWrap, recSlot.AccountWrapBytes, "recovery", true, acct, ws.AccountKey); err != nil {
		t.Fatalf("VerifyAccountWrap on web enrollment: %v", err)
	}
	fakeID, _ := hybridsig.Generate()
	v2Bad, _ := makeAccountWrapRec(tOrg, "webuser", "slot-rec", recSlot.Slot.PublicKey, 2, recSlot.AccountWrapBytes, SignerRef{SignerIdentity, "webuser", "1"}, fakeID)
	if err := VerifyAccountWrap(v2Bad, recSlot.AccountWrapBytes, "recovery", true, acct, nil); err == nil {
		t.Fatal("VerifyAccountWrap accepted identity-signed account-wrap for version 2")
	}
	if err := VerifyAccountWrap(recSlot.AccountWrap, recSlot.AccountWrapBytes, "recovery", true, &Account{Bundles: VerifyBundles(tOrg, "other", []Record{b})}, nil); err == nil {
		t.Fatal("VerifyAccountWrap accepted identity-signed wrap against empty/wrong-account bundle chain")
	}

	// OpenWebSession via recovery code on an account that ALSO has a verified device (P2 L1511-1513):
	// yields account + inbox keys, no identity private key, and nothing signed by a web-made key verifies as a bundle.
	vDev, vRes, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "carol", Email: "carol@example.com",
		DeviceID: "c1", ClientKind: "verify-extension",
		DeviceSlotID: "slot-c1", RecoverySlotID: "slot-crec",
		PersonalCalendarID: "cal-c", DefaultTaskListID: "cal-ct",
	})
	if err != nil {
		t.Fatal(err)
	}
	cBC := VerifyBundles(tOrg, "carol", []Record{vRes.Bundle})
	cDC := VerifyDeviceChain(tOrg, "carol", cBC.Identities, []Record{*vRes.DeviceRecord})
	cAcct := &Account{Bundles: cBC, Devices: cDC}
	cRec := vRes.Slots[1] // recovery slot
	cWS, err := OpenWebSession(tOrg, "carol", "carol@example.com", SlotRecovery, cRec.Slot.ID, vRes.RecoverySecret, cRec.Wrapped,
		cRec.AccountWrap, cRec.AccountWrapBytes, true, 1, vRes.InboxWrap, cAcct)
	if err != nil {
		t.Fatalf("OpenWebSession(recovery): %v", err)
	}
	if !bytes.Equal(cWS.AccountKey.PublicKey(), vDev.AccountKey.PublicKey()) || !bytes.Equal(cWS.InboxKey.PublicKey(), vDev.InboxKey.PublicKey()) {
		t.Fatal("web session opened wrong keys")
	}
	// A web session cannot forge a bundle, device, grant, roster or chain record under carol's account.
	rogueSign, _ := hybridsig.Generate()
	cHead := vRes.Bundle.Hash()
	forgedBundle, _ := buildBundle(tOrg, "carol", "carol@example.com", 2, [][32]byte{cHead},
		1, vDev.IdentitySign.Public().Bytes(), 1, cWS.AccountKey.PublicKey(), 1, cWS.InboxKey.PublicKey(),
		vRes.Bundle.Field("device chain head hash"), vRes.Bundle.Field("slot chain head hash"), nil,
		SignerRef{SignerIdentity, "carol", "1"}, rogueSign, nil, nil)
	if bc2 := VerifyBundles(tOrg, "carol", []Record{vRes.Bundle, forgedBundle}); bc2.Refused[forgedBundle.Hash()] == nil {
		t.Fatal("forged bundle from unverified web session verified")
	}
	forgedDev, _ := makeDeviceAdd(tOrg, "carol", 2, [][32]byte{vRes.DeviceRecord.Hash()}, Device{
		ID: "web-rogue", Kind: "bridge", XWing: cWS.AccountKey.PublicKey(), Signing: rogueSign.Public().Bytes(),
	}, SignerRef{SignerDevice, "carol", "c1"}, rogueSign)
	if dc2 := VerifyDeviceChain(tOrg, "carol", cBC.Identities, []Record{*vRes.DeviceRecord, forgedDev}); dc2.Refused[forgedDev.Hash()] == nil {
		t.Fatal("forged device record from unverified web session verified")
	}
	// OpenWebSession refuses passphrase and device slots.
	if _, err := OpenWebSession(tOrg, "carol", "carol@example.com", SlotDevice, "slot-c1", vRes.RecoverySecret, cRec.Wrapped,
		cRec.AccountWrap, cRec.AccountWrapBytes, true, 1, vRes.InboxWrap, cAcct); err == nil {
		t.Fatal("OpenWebSession accepted device slot kind")
	}
}

func TestV2LifecycleSASDeviceAdd(t *testing.T) {
	dev1, res1, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a1", ClientKind: "bridge",
		DeviceSlotID: "slot-a1", RecoverySlotID: "slot-rec",
		PersonalCalendarID: "cal-a", DefaultTaskListID: "cal-at",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := VerifyBundles(tOrg, "alice", []Record{res1.Bundle})
	dc := VerifyDeviceChain(tOrg, "alice", bc.Identities, []Record{*res1.DeviceRecord})
	var slotRecs []Record
	for _, sl := range res1.Slots {
		slotRecs = append(slotRecs, sl.Descriptor)
	}
	sc := VerifySlotChain(tOrg, "alice", bc.Identities, dc, slotRecs)
	acct := &Account{Bundles: bc, Devices: dc}

	// Build a pin checkpoint to transfer inside the SAS seal.
	pinStates, _ := VerifyPinChain(tOrg, "alice", acct, []Record{res1.PinsRecord}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, res1.PinsSealed)
	}, newMemPinChains())
	cp, err := pinStates[res1.PinsRecord.Hash()].Checkpoint("alice", [][32]byte{res1.PinsRecord.Hash()}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Device 2 generates its own keys and starts a Link.
	d2XWing, _ := NewKeyPair()
	d2Sign, _ := hybridsig.Generate()
	p1, err := dev1.LinkParty()
	if err != nil {
		t.Fatal(err)
	}
	p2 := LinkParty{Role: LinkNew, DeviceID: "a2", XWingKey: d2XWing.PublicKey(), SigningKey: d2Sign.Public().Bytes(), ClientKind: "android"}

	l1, c1, err := NewLink(p1)
	if err != nil {
		t.Fatal(err)
	}
	l2, c2, err := NewLink(p2)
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
	sas1, err := l1.PeerRevealed(tOrg, "alice", rev2)
	if err != nil {
		t.Fatal(err)
	}
	sas2, err := l2.PeerRevealed(tOrg, "alice", rev1)
	if err != nil || sas1 != sas2 {
		t.Fatalf("SAS mismatch: %v", err)
	}

	// Safety: wrong confirmed SAS is refused (P2 L1500-1501).
	wrongSAS := sas1
	wrongSAS[0] ^= 1
	if _, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1, Peer: rev2, ConfirmedSAS: wrongSAS,
		NewSlotID: "slot-a2", Bundles: bc, Devices: dc, Slots: sc,
	}); !errors.Is(err, ErrTrust) {
		t.Fatalf("AddDevice with mismatched SAS: got %v, want ErrTrust", err)
	}

	// Safety: relay substituting new device's X-Wing key after commitment is refused.
	rogueXWing, _ := NewKeyPair()
	tamperedPeer := rev2
	tamperedPeer.XWingKey = rogueXWing.PublicKey()
	if _, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1, Peer: tamperedPeer, ConfirmedSAS: sas1,
		NewSlotID: "slot-a2", Bundles: bc, Devices: dc, Slots: sc,
	}); !errors.Is(err, ErrTrust) {
		t.Fatalf("AddDevice with substituted key: got %v, want ErrTrust", err)
	}

	// Happy path with confirmed SAS and transferred pin checkpoint.
	addRes, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1, Peer: rev2, ConfirmedSAS: sas1,
		NewSlotID: "slot-a2", Bundles: bc, Devices: dc, Slots: sc,
		PinCheckpoint: &cp,
	})
	if err != nil {
		t.Fatalf("AddDevice: %v", err)
	}
	bc2 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, roundTripRecord(t, addRes.Bundle)})
	dc2 := VerifyDeviceChain(tOrg, "alice", bc2.Identities, []Record{*res1.DeviceRecord, roundTripRecord(t, addRes.DeviceRecord)})
	sc2 := VerifySlotChain(tOrg, "alice", bc2.Identities, dc2, append(slotRecs, roundTripRecord(t, addRes.SlotRecord)))
	if len(bc2.Refused) != 0 || len(dc2.Refused) != 0 || len(sc2.Refused) != 0 || len(dc2.Devices) != 2 || len(sc2.Slots) != 3 {
		t.Fatalf("post-add chains: bcRef=%v dcRef=%v scRef=%v devs=%d slots=%d", bc2.Refused, dc2.Refused, sc2.Refused, len(dc2.Devices), len(sc2.Slots))
	}

	// AcceptDeviceAdd refuses wrong confirmed SAS, mismatched bundle head, and accepts matching SAS.
	if _, _, err := AcceptDeviceAdd(tOrg, "alice", "alice@example.com", "a2", "android", d2XWing, d2Sign, l2, rev1, wrongSAS, addRes.TransferSealed, bc2); !errors.Is(err, ErrTrust) {
		t.Fatalf("AcceptDeviceAdd wrong SAS: got %v, want ErrTrust", err)
	}
	_, otherRes, _ := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "other", Email: "other@example.com",
		DeviceID: "o1", ClientKind: "bridge", DeviceSlotID: "so1", RecoverySlotID: "sorec",
		PersonalCalendarID: "co1", DefaultTaskListID: "co2",
	})
	otherBC := VerifyBundles(tOrg, "other", []Record{otherRes.Bundle})
	if _, _, err := AcceptDeviceAdd(tOrg, "alice", "alice@example.com", "a2", "android", d2XWing, d2Sign, l2, rev1, sas2, addRes.TransferSealed, otherBC); !errors.Is(err, ErrLifecycle) {
		t.Fatalf("AcceptDeviceAdd wrong-account bundle: got %v, want ErrLifecycle", err)
	}
	_, altAliceRes, _ := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a9", ClientKind: "bridge", DeviceSlotID: "sa9", RecoverySlotID: "sarec",
		PersonalCalendarID: "ca1", DefaultTaskListID: "ca2",
	})
	altAliceBC := VerifyBundles(tOrg, "alice", []Record{altAliceRes.Bundle})
	if _, _, err := AcceptDeviceAdd(tOrg, "alice", "alice@example.com", "a2", "android", d2XWing, d2Sign, l2, rev1, sas2, addRes.TransferSealed, altAliceBC); !errors.Is(err, ErrWrap) {
		t.Fatalf("AcceptDeviceAdd mismatched bundle keys: got %v, want ErrWrap", err)
	}
	dev2, transferredPins, err := AcceptDeviceAdd(tOrg, "alice", "alice@example.com", "a2", "android", d2XWing, d2Sign, l2, rev1, sas2, addRes.TransferSealed, bc2)
	if err != nil {
		t.Fatalf("AcceptDeviceAdd: %v", err)
	}
	if !bytes.Equal(dev2.AccountKey.PublicKey(), dev1.AccountKey.PublicKey()) ||
		!bytes.Equal(dev2.IdentitySign.Public().Bytes(), dev1.IdentitySign.Public().Bytes()) ||
		!bytes.Equal(dev2.InboxKey.PublicKey(), dev1.InboxKey.PublicKey()) {
		t.Fatal("device 2 transferred keys mismatch")
	}
	if transferredPins == nil {
		t.Fatal("transferred pin checkpoint missing")
	}
	if defCal, ok := transferredPins.DefaultCalendar("alice"); !ok || defCal != "cal-a" {
		t.Fatalf("transferred default calendar: got %q, %v", defCal, ok)
	}
	// Duplicate device ID or duplicate slot ID is refused.
	if _, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1, Peer: rev2, ConfirmedSAS: sas1,
		NewSlotID: "slot-a2-dup", Bundles: bc2, Devices: dc2, Slots: sc2,
	}); err == nil {
		t.Fatal("AddDevice allowed re-adding an existing device ID")
	}
}

func TestV2LifecycleRevokeDeviceAndPinStanding(t *testing.T) {
	// Enroll device a1, add device a2 via SAS.
	dev1, res1, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a1", ClientKind: "bridge",
		DeviceSlotID: "slot-a1", RecoverySlotID: "slot-rec",
		PersonalCalendarID: "cal-a", DefaultTaskListID: "cal-at",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc1 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle})
	dc1 := VerifyDeviceChain(tOrg, "alice", bc1.Identities, []Record{*res1.DeviceRecord})
	slotRecs := []Record{res1.Slots[0].Descriptor, res1.Slots[1].Descriptor}
	sc1 := VerifySlotChain(tOrg, "alice", bc1.Identities, dc1, slotRecs)

	d2XWing, _ := NewKeyPair()
	d2Sign, _ := hybridsig.Generate()
	p1, _ := dev1.LinkParty()
	p2 := LinkParty{Role: LinkNew, DeviceID: "a2", XWingKey: d2XWing.PublicKey(), SigningKey: d2Sign.Public().Bytes(), ClientKind: "android"}
	l1, c1, _ := NewLink(p1)
	l2, c2, _ := NewLink(p2)
	rev1, _ := l1.PeerCommitted(c2)
	rev2, _ := l2.PeerCommitted(c1)
	sas, _ := l1.PeerRevealed(tOrg, "alice", rev2)
	_, _ = l2.PeerRevealed(tOrg, "alice", rev1)
	addRes, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1, Peer: rev2, ConfirmedSAS: sas,
		NewSlotID: "slot-a2", Bundles: bc1, Devices: dc1, Slots: sc1,
	})
	if err != nil {
		t.Fatal(err)
	}
	bc2 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, addRes.Bundle})
	dc2 := VerifyDeviceChain(tOrg, "alice", bc2.Identities, []Record{*res1.DeviceRecord, addRes.DeviceRecord})
	slotRecs2 := append(slices.Clone(slotRecs), addRes.SlotRecord)
	sc2 := VerifySlotChain(tOrg, "alice", bc2.Identities, dc2, slotRecs2)
	dev2, _, err := AcceptDeviceAdd(tOrg, "alice", "alice@example.com", "a2", "android", d2XWing, d2Sign, l2, rev1, sas, addRes.TransferSealed, bc2)
	if err != nil {
		t.Fatal(err)
	}

	// Device a2 writes a pre-cutoff pins delta (sets default calendar to cal-a2).
	preDelta := PinPayload{Changes: []PinChange{{Key: PinKey(PinDefaultCalendar, s2b("alice")), Op: "set", Value: s2b("cal-a2")}}}
	prePlain, _ := preDelta.Encode()
	preSealed, _, err := SealPins(dev1.AccountKey.PublicKey(), tOrg, "alice", 1, 2, prePlain)
	if err != nil {
		t.Fatal(err)
	}
	ph1, _ := EncodeHashes(res1.PinsRecord.Hash())
	pin2, _ := NewRecord(TypePins, tOrg, s2b("alice"), encInt(2), ph1, sum(preSealed))
	pin2, _ = dev2.signDevice(pin2)

	// Stored slots include a1, recovery, a2, plus an unsigned web-added passkey slot (must NOT receive wrap!).
	webExtraKey, _ := NewKeyPair()
	stored := []Slot{
		res1.Slots[0].Slot,
		res1.Slots[1].Slot,
		{ID: "slot-a2", Kind: "device", PublicKey: d2XWing.PublicKey()},
		{ID: "slot-web-unsigned", Kind: "passkey", PublicKey: webExtraKey.PublicKey()},
	}
	cutoffs := []Cutoff{
		{ChainID: ChainID("slot", "alice"), Head: sc2.Heads[0], Current: true},
		{ChainID: ChainID("pins", "alice"), Head: pin2.Hash(), Current: true},
	}

	// Safety: a device cannot revoke itself (EE9(1)).
	if _, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev2, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs,
		Bundles: bc2, Devices: dc2, Slots: sc2, StoredSlots: stored,
	}); !errors.Is(err, ErrLifecycle) {
		t.Fatalf("RevokeDevice self-revocation: got %v, want ErrLifecycle", err)
	}
	// Safety: wrong slot ID (e.g. trying to retire recovery slot instead of a2's device slot) is refused.
	if _, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-rec", Cutoffs: cutoffs,
		Bundles: bc2, Devices: dc2, Slots: sc2, StoredSlots: stored,
	}); err == nil {
		t.Fatal("RevokeDevice accepted non-device slot as TargetSlotID")
	}

	// Revoke a2 from a1.
	revRes, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs,
		Bundles: bc2, Devices: dc2, Slots: sc2, StoredSlots: stored,
		Memberships: AccountMemberships{
			Groups: []string{"g-team"},
			Calendars: map[string]string{
				"cal-a": "owner", "cal-ed": "editor", "cal-mgr": "manager", "cal-rd": "reader",
			},
		},
	})
	if err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	// Rotate-at-once plan matches EE9(1).
	if !slices.Equal(revRes.Rotations.RotateNowGroups, []string{"g-team"}) ||
		!slices.Equal(revRes.Rotations.RotateNowCalendars, []string{"cal-a", "cal-ed", "cal-mgr"}) ||
		!slices.Equal(revRes.Rotations.MarkRotateRequired, []string{"cal-rd"}) {
		t.Fatalf("unexpected rotation plan: %+v", revRes.Rotations)
	}

	// Post-revoke chains verify cleanly and slot-a2 is gone.
	bc3 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, addRes.Bundle, roundTripRecord(t, revRes.Bundle)})
	dc3 := VerifyDeviceChain(tOrg, "alice", bc3.Identities, []Record{*res1.DeviceRecord, addRes.DeviceRecord, roundTripRecord(t, revRes.DeviceRevoke)})
	sc3 := VerifySlotChain(tOrg, "alice", bc3.Identities, dc3, append(slices.Clone(slotRecs2), roundTripRecord(t, revRes.SlotRemove)))
	if len(bc3.Refused) != 0 || len(dc3.Refused) != 0 || len(sc3.Refused) != 0 {
		t.Fatalf("post-revoke refused: bc=%v dc=%v sc=%v", bc3.Refused, dc3.Refused, sc3.Refused)
	}
	if _, live := dc3.Devices["a2"]; live {
		t.Fatal("a2 still live after revoke")
	}
	if _, exists := sc3.Slots["slot-a2"]; exists {
		t.Fatal("slot-a2 still in slot chain after revoke")
	}
	// Account wraps go ONLY to slot-a1 and slot-rec — NEVER to slot-a2 or slot-web-unsigned.
	if len(revRes.AccountWraps) != 2 {
		t.Fatalf("expected 2 surviving wraps, got %d", len(revRes.AccountWraps))
	}
	for _, w := range revRes.AccountWraps {
		if w.SlotID == "slot-a2" || w.SlotID == "slot-web-unsigned" {
			t.Fatalf("new account key wrapped to retired/unsigned slot %s", w.SlotID)
		}
		if _, err := OpenAccountFromSlotV2(tOrg, "alice", d2XWing, SlotDevice, w.SlotID, w.Record, w.Ciphertext, true, &Account{Bundles: bc3, Devices: dc3}); err == nil {
			t.Fatal("revoked device opened new account key wrap")
		}
	}
	// Revoked device's pre-revoke account key cannot open the new inbox key.
	if _, err := OpenInboxKeyV2(tOrg, "alice", 2, 2, dev2.AccountKey, revRes.InboxWrap, &Account{Bundles: bc3, Devices: dc3}); err == nil {
		t.Fatal("revoked device's old account key opened new inbox key")
	}

	// Scoped revocation on pins (P2 L1529-1533):
	// pin2 (before cutoff) stands in full; pin3 (a2 post-cutoff trying to change default-calendar + add block)
	// ONLY narrows (block applies, default-calendar change ignored); post-cutoff checkpoint from a2 is REFUSED!
	candTuple := IdentityTuple(1, dev1.IdentitySign.Public().Bytes())
	candRoot := CandidateRoot("bob", [][]byte{candTuple})
	postDelta := PinPayload{Changes: []PinChange{
		{Key: PinKey(PinDefaultCalendar, s2b("alice")), Op: "set", Value: s2b("cal-hijacked")},
		{Key: PinKey(PinBlock, s2b("bob"), candRoot[:]), Op: "set", Value: mustList(candTuple)},
	}}
	postPlain, _ := postDelta.Encode()
	postSealed, _, _ := SealPins(dev1.AccountKey.PublicKey(), tOrg, "alice", 1, 3, postPlain)
	ph2, _ := EncodeHashes(pin2.Hash())
	pin3, _ := NewRecord(TypePins, tOrg, s2b("alice"), encInt(3), ph2, sum(postSealed))
	pin3, _ = dev2.signDevice(pin3)

	acct3 := &Account{Bundles: bc3, Devices: dc3}
	sealedMap := map[[32]byte][]byte{
		res1.PinsRecord.Hash(): res1.PinsSealed,
		pin2.Hash():            preSealed,
		pin3.Hash():            postSealed,
	}
	pinStates, pinRef := VerifyPinChain(tOrg, "alice", acct3, []Record{res1.PinsRecord, pin2, pin3}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, sealedMap[r.Hash()])
	}, newMemPinChains())
	if len(pinRef) != 0 {
		t.Fatalf("VerifyPinChain refused valid/narrow records: %v", pinRef)
	}
	// pin2 (pre-cutoff) applied default-calendar = cal-a2; pin3 (post-cutoff) did NOT change it to cal-hijacked,
	// yet pin3's monotonic narrowing block DID apply!
	st3 := pinStates[pin3.Hash()]
	if defCal, ok := st3.DefaultCalendar("alice"); !ok || defCal != "cal-a2" {
		t.Fatalf("post-cutoff default-calendar: got %q (%v), want cal-a2", defCal, ok)
	}
	if _, blocked := st3.entries[string(PinKey(PinBlock, s2b("bob"), candRoot[:]))]; !blocked {
		t.Fatal("post-cutoff narrowing block from revoked device did not apply")
	}
	// Post-cutoff checkpoint signed by revoked a2 is REFUSED outright (L553).
	badCP, _ := pinStates[pin2.Hash()].Checkpoint("alice", [][32]byte{pin2.Hash()}, nil)
	badCPPlain, _ := badCP.Encode()
	badCPSealed, _, _ := SealPins(dev1.AccountKey.PublicKey(), tOrg, "alice", 1, 3, badCPPlain)
	pinCP, _ := NewRecord(TypePins, tOrg, s2b("alice"), encInt(3), ph2, sum(badCPSealed))
	pinCP, _ = dev2.signDevice(pinCP)
	sealedMap[pinCP.Hash()] = badCPSealed
	_, cpRef := VerifyPinChain(tOrg, "alice", acct3, []Record{res1.PinsRecord, pin2, pinCP}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, sealedMap[r.Hash()])
	}, newMemPinChains())
	if cpRef[pinCP.Hash()] == nil {
		t.Fatal("post-cutoff checkpoint signed by revoked device was accepted")
	}

	// Two record #1s on pins chain are both refused (ErrRoots), and identity key cannot sign record #2.
	p1Alt, p1AltSealed, err := makeInitialPins(tOrg, "alice", 1, dev1.AccountKey, nil, "cal-alt", dev1.devRef(), dev1.DeviceSign)
	if err != nil {
		t.Fatal(err)
	}
	sealedMap[p1Alt.Hash()] = p1AltSealed
	_, multiRef := VerifyPinChain(tOrg, "alice", acct3, []Record{res1.PinsRecord, p1Alt}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, sealedMap[r.Hash()])
	}, newMemPinChains())
	if !errors.Is(multiRef[res1.PinsRecord.Hash()], ErrRoots) || !errors.Is(multiRef[p1Alt.Hash()], ErrRoots) {
		t.Fatalf("two pins record #1s not refused with ErrRoots: %v", multiRef)
	}
	pin2ByID, _ := NewRecord(TypePins, tOrg, s2b("alice"), encInt(2), ph1, sum(preSealed))
	_ = pin2ByID.Sign(dev1.idRef(), dev1.IdentitySign)
	sealedMap[pin2ByID.Hash()] = preSealed
	_, idRec2Ref := VerifyPinChain(tOrg, "alice", acct3, []Record{res1.PinsRecord, pin2ByID}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, sealedMap[r.Hash()])
	}, newMemPinChains())
	if idRec2Ref[pin2ByID.Hash()] == nil {
		t.Fatal("VerifyPinChain accepted identity-signed record #2")
	}
	// Wrong-account DeviceChain is refused in VerifyPinChain even if device ID collides.
	wrongDC := &DeviceChain{Account: "mallory", Known: dc3.Known, Endings: Endings{}}
	if _, wrongDCRef := VerifyPinChain(tOrg, "alice", &Account{Bundles: bc3, Devices: wrongDC}, []Record{res1.PinsRecord}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, dev1.AccountKey, 1, sealedMap[r.Hash()])
	}, newMemPinChains()); wrongDCRef[res1.PinsRecord.Hash()] == nil {
		t.Fatal("VerifyPinChain accepted wrong-account DeviceChain")
	}

	// Previous-key row signed by a later-revoked device still opens older version (P2 L1584-1586).
	pkByA2Bytes, _ := SealPreviousAccountV2(tOrg, "alice", 1, 2, revRes.UpdatedDevice.AccountKey.PublicKey(), dev1.AccountKey)
	pkByA2, _ := makePreviousKeyRec(tOrg, "alice", 1, dev1.AccountKey.PublicKey(), 2, pkByA2Bytes, dev2.devRef(), dev2.DeviceSign)
	openedOld, err := OpenPreviousAccountV2(tOrg, "alice", revRes.UpdatedDevice.AccountKey, pkByA2, pkByA2Bytes, acct3)
	if err != nil || !bytes.Equal(openedOld.PublicKey(), dev1.AccountKey.PublicKey()) {
		t.Fatalf("OpenPreviousAccountV2 signed by later-revoked a2: %v", err)
	}
	// Previous-key row whose opened key differs from the bundle chain is refused.
	fakeOld, _ := NewKeyPair()
	badPKBytes, _ := SealPreviousAccountV2(tOrg, "alice", 1, 2, revRes.UpdatedDevice.AccountKey.PublicKey(), fakeOld)
	badPK, _ := makePreviousKeyRec(tOrg, "alice", 1, fakeOld.PublicKey(), 2, badPKBytes, dev1.devRef(), dev1.DeviceSign)
	if _, err := OpenPreviousAccountV2(tOrg, "alice", revRes.UpdatedDevice.AccountKey, badPK, badPKBytes, acct3); err == nil {
		t.Fatal("OpenPreviousAccountV2 accepted a key not matching the bundle chain")
	}

	// ExcludeSlots inside RevokeDevice skips an additional locally-revoked slot even if still in slot chain.
	revExcl, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs,
		Bundles: bc2, Devices: dc2, Slots: sc2, StoredSlots: stored, ExcludeSlots: map[string]bool{"slot-rec": true},
	})
	if err != nil {
		t.Fatalf("RevokeDevice(ExcludeSlots): %v", err)
	}
	for _, w := range revExcl.AccountWraps {
		if w.SlotID == "slot-rec" {
			t.Fatal("RevokeDevice wrapped to slot in ExcludeSlots")
		}
	}

	// Uncommitted revoke: server never commits revoke and still serves slot-a2; revoker excludes it and alerts (P2 L1579-1580).
	uncommittedWraps, alerts, err := WrapNewAccountKeyToAllowed(tOrg, "alice", dev1, bc2, sc2, stored, map[string]bool{"slot-a2": true}, 2, revRes.UpdatedDevice.AccountKey)
	if err != nil {
		t.Fatalf("WrapNewAccountKeyToAllowed: %v", err)
	}
	for _, w := range uncommittedWraps {
		if w.SlotID == "slot-a2" {
			t.Fatal("wrapped new account key to uncommitted-revoked device")
		}
	}
	if len(alerts) != 1 || alerts[0].Kind != "uncommitted-revoke" {
		t.Fatalf("expected uncommitted-revoke alert, got %+v", alerts)
	}

	// Optional identity rotation on revoke (when lost device wasn't wiped, EE9(1)):
	// carries 2 signatures (new + old identity key), so KeyChange stays false; seals new identity only to a1.
	rotIDRes, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs,
		Bundles: bc2, Devices: dc2, Slots: sc2, StoredSlots: stored, RotateIdentity: true,
	})
	if err != nil {
		t.Fatalf("RevokeDevice(RotateIdentity): %v", err)
	}
	if len(rotIDRes.Bundle.Sigs) != 2 {
		t.Fatalf("identity rotation bundle sigs: got %d, want 2", len(rotIDRes.Bundle.Sigs))
	}
	bcRot := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, addRes.Bundle, rotIDRes.Bundle})
	if len(bcRot.Refused) != 0 || bcRot.KeyChange {
		t.Fatalf("signed identity rotation: refused=%v keyChange=%v", bcRot.Refused, bcRot.KeyChange)
	}
	if _, hasA2 := rotIDRes.IdentityWraps["a2"]; hasA2 {
		t.Fatal("rotated identity key sealed to revoked device a2")
	}
	if _, err := OpenIdentityKeyV2(tOrg, "alice", "a1", "bridge", dev1.DeviceXWing, 2, rotIDRes.IdentityWraps["a1"]); err != nil {
		t.Fatalf("surviving device a1 couldn't open rotated identity key: %v", err)
	}

	// Enroll a third device a3 via SAS and verify that ExcludeSlots, ExcludeDevices, and
	// omission from StoredSlots all prevent a3 from receiving a rotated identity key (and
	// ExcludeDevices also prevents a3 from receiving a new account wrap).
	d3XWing, _ := NewKeyPair()
	d3Sign, _ := hybridsig.Generate()
	p1For3, _ := dev1.LinkParty()
	p3 := LinkParty{Role: LinkNew, DeviceID: "a3", XWingKey: d3XWing.PublicKey(), SigningKey: d3Sign.Public().Bytes(), ClientKind: "ios"}
	l1For3, c1For3, _ := NewLink(p1For3)
	l3, c3, _ := NewLink(p3)
	rev1For3, _ := l1For3.PeerCommitted(c3)
	rev3, _ := l3.PeerCommitted(c1For3)
	sas3, _ := l1For3.PeerRevealed(tOrg, "alice", rev3)
	_, _ = l3.PeerRevealed(tOrg, "alice", rev1For3)
	add3Res, err := AddDevice(AddDeviceIn{
		Existing: dev1, Link: l1For3, Peer: rev3, ConfirmedSAS: sas3,
		NewSlotID: "slot-a3", Bundles: bc2, Devices: dc2, Slots: sc2,
	})
	if err != nil {
		t.Fatalf("AddDevice(a3): %v", err)
	}
	bc3Devs := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, addRes.Bundle, add3Res.Bundle})
	dc3Devs := VerifyDeviceChain(tOrg, "alice", bc3Devs.Identities, []Record{*res1.DeviceRecord, addRes.DeviceRecord, add3Res.DeviceRecord})
	sc3Devs := VerifySlotChain(tOrg, "alice", bc3Devs.Identities, dc3Devs, append(slices.Clone(slotRecs2), add3Res.SlotRecord))
	stored3 := append(slices.Clone(stored), Slot{ID: "slot-a3", Kind: "device", PublicKey: d3XWing.PublicKey()})
	cutoffs3 := []Cutoff{
		{ChainID: ChainID("slot", "alice"), Head: sc3Devs.Heads[0], Current: true},
		{ChainID: ChainID("pins", "alice"), Head: pin2.Hash(), Current: true},
	}

	// 1. ExcludeSlots: {"slot-a3": true} excludes a3 from BOTH AccountWraps and IdentityWraps.
	rotExclSlot, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs3,
		Bundles: bc3Devs, Devices: dc3Devs, Slots: sc3Devs, StoredSlots: stored3,
		ExcludeSlots: map[string]bool{"slot-a3": true}, RotateIdentity: true,
	})
	if err != nil {
		t.Fatalf("RevokeDevice(ExcludeSlots+RotateIdentity): %v", err)
	}
	if _, hasA3 := rotExclSlot.IdentityWraps["a3"]; hasA3 {
		t.Fatal("rotated identity key sealed to device a3 excluded via ExcludeSlots")
	}
	for _, w := range rotExclSlot.AccountWraps {
		if w.SlotID == "slot-a3" {
			t.Fatal("new account key wrapped to slot-a3 excluded via ExcludeSlots")
		}
	}
	for devID, w := range rotExclSlot.IdentityWraps {
		if _, err := OpenIdentityKeyV2(tOrg, "alice", "a3", "ios", d3XWing, 2, w); err == nil {
			t.Fatalf("excluded device a3 opened rotated identity wrap for %s", devID)
		}
	}

	// 2. ExcludeDevices: {"a3": true} excludes a3 from BOTH AccountWraps and IdentityWraps.
	rotExclDev, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs3,
		Bundles: bc3Devs, Devices: dc3Devs, Slots: sc3Devs, StoredSlots: stored3,
		ExcludeDevices: map[string]bool{"a3": true}, RotateIdentity: true,
	})
	if err != nil {
		t.Fatalf("RevokeDevice(ExcludeDevices+RotateIdentity): %v", err)
	}
	if _, hasA3 := rotExclDev.IdentityWraps["a3"]; hasA3 {
		t.Fatal("rotated identity key sealed to device a3 excluded via ExcludeDevices")
	}
	for _, w := range rotExclDev.AccountWraps {
		if w.SlotID == "slot-a3" {
			t.Fatal("new account key wrapped to slot-a3 excluded via ExcludeDevices")
		}
	}

	// 3. A device whose slot is not in post-removal allowed (omitted from StoredSlots) receives
	// no rotated identity key either.
	rotMissingSlot, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs3,
		Bundles: bc3Devs, Devices: dc3Devs, Slots: sc3Devs, StoredSlots: stored, // omits slot-a3
		RotateIdentity: true,
	})
	if err != nil {
		t.Fatalf("RevokeDevice(missing slot-a3): %v", err)
	}
	if _, hasA3 := rotMissingSlot.IdentityWraps["a3"]; hasA3 {
		t.Fatal("rotated identity key sealed to device a3 not in post-removal allowed slots")
	}
	if _, hasA1 := rotMissingSlot.IdentityWraps["a1"]; !hasA1 {
		t.Fatal("surviving device a1 missing rotated identity wrap")
	}

	// 4. Revoker cannot exclude itself via ExcludeDevices or ExcludeSlots.
	if _, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs3,
		Bundles: bc3Devs, Devices: dc3Devs, Slots: sc3Devs, StoredSlots: stored3,
		ExcludeDevices: map[string]bool{"a1": true}, RotateIdentity: true,
	}); !errors.Is(err, ErrLifecycle) {
		t.Fatalf("RevokeDevice(ExcludeDevices revoker): got %v, want ErrLifecycle", err)
	}
	if _, err := RevokeDevice(RevokeDeviceIn{
		Revoker: dev1, TargetDeviceID: "a2", TargetSlotID: "slot-a2", Cutoffs: cutoffs3,
		Bundles: bc3Devs, Devices: dc3Devs, Slots: sc3Devs, StoredSlots: stored3,
		ExcludeSlots: map[string]bool{"slot-a1": true}, RotateIdentity: true,
	}); !errors.Is(err, ErrLifecycle) {
		t.Fatalf("RevokeDevice(ExcludeSlots revoker): got %v, want ErrLifecycle", err)
	}
}

func TestV2LifecycleCompromiseRecoveryAndPending(t *testing.T) {
	prf := bytes.Repeat([]byte{0x91}, 32)
	dev1, res1, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a1", ClientKind: "bridge",
		DeviceSlotID: "slot-a1", RecoverySlotID: "slot-rec1",
		PasskeySlotID: "slot-pk1", PasskeyPRF: prf,
		PersonalCalendarID: "cal-a", DefaultTaskListID: "cal-at",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enroll bob (co-member of group g1).
	bobDev, bobRes, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "bob", Email: "bob@example.com",
		DeviceID: "b1", ClientKind: "android",
		DeviceSlotID: "slot-b1", RecoverySlotID: "slot-brec",
		PersonalCalendarID: "cal-b", DefaultTaskListID: "cal-bt",
	})
	if err != nil {
		t.Fatal(err)
	}

	bcA1 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle})
	dcA1 := VerifyDeviceChain(tOrg, "alice", bcA1.Identities, []Record{*res1.DeviceRecord})
	var slotRecsA1 []Record
	var storedA1 []Slot
	for _, sl := range res1.Slots {
		slotRecsA1 = append(slotRecsA1, sl.Descriptor)
		storedA1 = append(storedA1, sl.Slot)
	}
	scA1 := VerifySlotChain(tOrg, "alice", bcA1.Identities, dcA1, slotRecsA1)

	// Reusing a retired slot ID is refused.
	if _, err := CompromiseRecovery(CompromiseRecoveryIn{
		Actor: dev1, Bundles: bcA1, Devices: dcA1, Slots: scA1, StoredSlots: storedA1, NewRecoverySlotID: "slot-rec1",
	}); err == nil {
		t.Fatal("CompromiseRecovery allowed reusing retired slot ID")
	}

	// Run compromise recovery with a fresh recovery slot ID.
	cr, err := CompromiseRecovery(CompromiseRecoveryIn{
		Actor: dev1, Bundles: bcA1, Devices: dcA1, Slots: scA1, StoredSlots: storedA1,
		NewRecoverySlotID: "slot-rec2",
		Memberships:       AccountMemberships{Groups: []string{"g1"}, Calendars: map[string]string{"cal-a": "owner", "cal-g": "editor"}},
	})
	if err != nil {
		t.Fatalf("CompromiseRecovery: %v", err)
	}
	bcA2 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, roundTripRecord(t, cr.Bundle)})
	scA2 := VerifySlotChain(tOrg, "alice", bcA2.Identities, dcA1, append(slices.Clone(slotRecsA1), cr.SlotRecords...))
	if len(bcA2.Refused) != 0 || len(scA2.Refused) != 0 {
		t.Fatalf("post-compromise chains refused: bc=%v sc=%v", bcA2.Refused, scA2.Refused)
	}
	// Retired passkey & recovery slots are gone from the slot chain and got NO wrap of v2 (P2 L1518-1520).
	if _, exists := scA2.Slots["slot-rec1"]; exists {
		t.Fatal("retired recovery slot still in slot chain")
	}
	if _, exists := scA2.Slots["slot-pk1"]; exists {
		t.Fatal("retired passkey slot still in slot chain")
	}
	oldRecSlot, _ := OpenSlotV2(tOrg, "alice", "slot-rec1", SlotRecovery, res1.RecoverySecret, res1.Slots[1].Wrapped)
	oldPKSlot, _ := OpenSlotV2(tOrg, "alice", "slot-pk1", SlotPasskey, prf, res1.Slots[2].Wrapped)
	acctA2 := &Account{Bundles: bcA2, Devices: dcA1}
	for _, w := range cr.AccountWraps {
		if w.SlotID == "slot-rec1" || w.SlotID == "slot-pk1" {
			t.Fatalf("v2 wrapped to retired slot %s", w.SlotID)
		}
		if _, err := OpenAccountFromSlotV2(tOrg, "alice", oldRecSlot, SlotRecovery, w.SlotID, w.Record, w.Ciphertext, true, acctA2); err == nil {
			t.Fatal("retired recovery slot opened v2")
		}
		if _, err := OpenAccountFromSlotV2(tOrg, "alice", oldPKSlot, SlotPasskey, w.SlotID, w.Record, w.Ciphertext, true, acctA2); err == nil {
			t.Fatal("retired passkey slot opened v2")
		}
	}
	// New recovery code opens slot-rec2 -> account key v2.
	newRecSlot, err := OpenSlotV2(tOrg, "alice", "slot-rec2", SlotRecovery, cr.NewRecoverySec, cr.NewRecoveryWrap)
	if err != nil {
		t.Fatalf("open new recovery slot: %v", err)
	}
	var rec2Wrap SlotAccountWrap
	for _, w := range cr.AccountWraps {
		if w.SlotID == "slot-rec2" {
			rec2Wrap = w
		}
	}
	if opened, err := OpenAccountFromSlotV2(tOrg, "alice", newRecSlot, SlotRecovery, "slot-rec2", rec2Wrap.Record, rec2Wrap.Ciphertext, true, acctA2); err != nil || !bytes.Equal(opened.PublicKey(), cr.UpdatedDevice.AccountKey.PublicKey()) {
		t.Fatalf("new recovery slot didn't open v2: %v", err)
	}

	// Build group g1 (alice + bob) and calendar cal-g (granted to g1) initially on pre-recovery v1.
	bcB := VerifyBundles(tOrg, "bob", []Record{bobRes.Bundle})
	dcB := VerifyDeviceChain(tOrg, "bob", bcB.Identities, []Record{*bobRes.DeviceRecord})
	dir := Directory{"alice": acctA2, "bob": {Bundles: bcB, Devices: dcB}}

	// Roster names alice's PRE-RECOVERY bundle (res1.Bundle), testing EE19 bundle-successor rule (P2 L1522-1525)!
	bhA1, bhA2, bhB := res1.Bundle.Hash(), cr.Bundle.Hash(), bobRes.Bundle.Hash()
	r1, _ := NewRecord(TypeRoster, tOrg, s2b("g1"), encInt(1), emptyList, s2b("add"), s2b("alice"), bhA1[:], s2b("no"), emptyList, emptyList)
	r1, _ = bobDev.signDevice(r1)
	rh1, _ := EncodeHashes(r1.Hash())
	r2, _ := NewRecord(TypeRoster, tOrg, s2b("g1"), encInt(2), rh1, s2b("add"), s2b("bob"), bhB[:], s2b("no"), emptyList, emptyList)
	r2, _ = dev1.signDevice(r2)
	roster := VerifyRoster(tOrg, "g1", dir, nil, []Record{r1, r2})
	rHead, _ := roster.Head()

	// Group g1 v1 wrapped to alice's pre-recovery bundle bhA1.
	gk1, _ := NewKeyPair()
	holdersG1 := mustList(bindB(s2b("account"), s2b("alice"), bhA1[:], s2b("no")), bindB(s2b("account"), s2b("bob"), bhB[:], s2b("no")))
	gRec1, _ := NewRecord(TypeChain, tOrg, s2b("group"), s2b("g1"), encInt(1), encInt(1), emptyList, s2b("create"), gk1.PublicKey(), holdersG1, emptyList, nil, rHead[:])
	gRec1, _ = dev1.signDevice(gRec1)
	gChain1 := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "g1", Dir: dir, Authority: roster}, []Record{gRec1})

	// Calendar cal-g granted to g1, v1 wrapped to g1's v1 head.
	gr1, _ := NewRecord(TypeGrant, tOrg, s2b("cal-g"), encInt(1), emptyList, s2b("grant"), s2b("group"), s2b("g1"), s2b("editor"), rHead[:], emptyList, emptyList)
	gr1, _ = dev1.signDevice(gr1)
	grantChain := VerifyGrants(tOrg, Grants{Calendar: "cal-g", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"g1": roster}}, []Record{gr1})
	grHead, _ := grantChain.Head()
	ck1, _ := NewCalendarKey("cal-g", 1)
	g1h := gRec1.Hash()
	holdersC1 := mustList(bindB(s2b("account"), s2b("alice"), bhA1[:], s2b("no")), bindB(s2b("group"), s2b("g1"), g1h[:], s2b("no")))
	cRec1, _ := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-g"), encInt(1), encInt(1), emptyList, s2b("create"), ck1.PublicKey(), holdersC1, emptyList, grHead[:], nil)
	cRec1, _ = dev1.signDevice(cRec1)
	calChain1 := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-g", Owner: "alice", Dir: dir, Authority: grantChain, Rosters: map[string]*AuthChain{"g1": roster}}, []Record{cRec1})

	// Without rotate_required ever set, ChainDueV2 detects both g1 and cal-g are due (P2 L1560-1562)!
	if !ChainDueV2(ChainDueIn{Chain: gChain1, Dir: dir, SelfAccount: "alice"}) {
		t.Fatal("g1 not reported due after alice's compromise recovery")
	}
	if !ChainDueV2(ChainDueIn{Chain: calChain1, Dir: dir, GroupChains: map[string]*KeyChain{"g1": gChain1}, SelfAccount: "alice"}) {
		t.Fatal("cal-g not reported due after alice's compromise recovery")
	}
	// A member who knows no other member's keys sees that much too, and nothing before it.
	if !OwnerKeyReplaced(calChain1, dir) {
		t.Fatal("a member doesn't see that the owner replaced their key")
	}
	if before := (Directory{"alice": {Bundles: VerifyBundles(tOrg, "alice", []Record{res1.Bundle})}}); OwnerKeyReplaced(calChain1, before) {
		t.Fatal("the owner's key counts as replaced while it is the one the version was made for")
	}
	// A suite-group calendar held ONLY by g1 (no direct alice entry) is ALSO due solely because g1 is due!
	holdersOnlyG := mustList(bindB(s2b("group"), s2b("g1"), g1h[:], s2b("no")))
	cOnlyG, _ := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-only-g"), encInt(1), encInt(1), emptyList, s2b("create"), ck1.PublicKey(), holdersOnlyG, emptyList, grHead[:], nil)
	cOnlyG, _ = bobDev.signDevice(cOnlyG)
	grOnlyG, _ := NewRecord(TypeGrant, tOrg, s2b("cal-only-g"), encInt(1), emptyList, s2b("grant"), s2b("group"), s2b("g1"), s2b("editor"), rHead[:], emptyList, emptyList)
	grOnlyG, _ = dev1.signDevice(grOnlyG)
	gOnlyGrant := VerifyGrants(tOrg, Grants{Calendar: "cal-only-g", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"g1": roster}}, []Record{grOnlyG})
	gOnlyHead, _ := gOnlyGrant.Head()
	cOnlyG, _ = NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-only-g"), encInt(1), encInt(1), emptyList, s2b("create"), ck1.PublicKey(), holdersOnlyG, emptyList, gOnlyHead[:], nil)
	cOnlyG, _ = bobDev.signDevice(cOnlyG)
	calOnlyG := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-only-g", Dir: dir, Authority: gOnlyGrant, Rosters: map[string]*AuthChain{"g1": roster}}, []Record{cOnlyG})
	if len(calOnlyG.Refused) != 0 {
		t.Fatalf("cal-only-g refused: %v", calOnlyG.Refused)
	}
	if !ChainDueV2(ChainDueIn{Chain: calOnlyG, Dir: dir, GroupChains: map[string]*KeyChain{"g1": gChain1}, SelfAccount: "bob"}) {
		t.Fatal("group-only calendar not reported due when its granted group g1 is due")
	}
	// RecoveryPending reports BOTH g1 and cal-g pending, and also reports a group-only calendar pending.
	pg, pc := RecoveryPending("alice", 2, bcA2, map[string]*KeyChain{"g1": gChain1}, map[string]*KeyChain{"cal-g": calChain1, "cal-only-g": calOnlyG})
	if !slices.Equal(pg, []string{"g1"}) || !slices.Equal(pc, []string{"cal-g", "cal-only-g"}) {
		t.Fatalf("RecoveryPending before rotation: groups=%v cals=%v", pg, pc)
	}
	// A share of pre-recovery v1 that merely updates alice's bundle hash to bhA2 NEVER clears RecoveryPending!
	g1PrevShare, _ := EncodeHashes(g1h)
	holdersG1Share := mustList(bindB(s2b("account"), s2b("alice"), bhA2[:], s2b("no")), bindB(s2b("account"), s2b("bob"), bhB[:], s2b("no")))
	gShareV1, _ := NewRecord(TypeChain, tOrg, s2b("group"), s2b("g1"), encInt(2), encInt(1), g1PrevShare, s2b("share"), gk1.PublicKey(), holdersG1Share, emptyList, nil, rHead[:])
	gShareV1, _ = bobDev.signDevice(gShareV1)
	gChain1Shared := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "g1", Dir: dir, Authority: roster}, []Record{gRec1, gShareV1})
	if len(gChain1Shared.Refused) != 0 {
		t.Fatalf("g1 v1 share refused: %v", gChain1Shared.Refused)
	}
	if pgS, _ := RecoveryPending("alice", 2, bcA2, map[string]*KeyChain{"g1": gChain1Shared}, nil); !slices.Equal(pgS, []string{"g1"}) {
		t.Fatalf("share of pre-recovery v1 cleared RecoveryPending: %v", pgS)
	}

	// Bob pins alice's identity from res1.Bundle (pre-recovery!) and rotates g1 using PlanRotationTargets:
	// by EE19's bundle-successor rule, bob wraps g1 v2 to alice's POST-RECOVERY account key v2 (bhA2)!
	bobPins := NewPinState()
	bobChains := newMemPinChains()
	bobChains.add(ChainID("bundle", "alice"), res1.Bundle)
	evA1 := HeadEvidence(ChainID("bundle", "alice"), res1.Bundle)
	bhA1List, _ := EncodeHashes(bhA1)
	bobPins, _ = applyDelta(tOrg, "bob", bobPins, nil, &PinPayload{
		Changes:  []PinChange{{Key: PinKey(PinContact, s2b("alice"), encInt(1), dev1.IdentitySign.Public().Bytes()), Op: "set", Value: bhA1List, Evidence: [][32]byte{evA1.Hash()}}},
		Evidence: []PinEvidence{evA1},
	}, PinFull, bobChains)

	wrapTo, pend := PlanRotationTargets("bob", []string{"alice", "bob"}, nil, dir, bobPins, nil)
	if len(pend) != 0 || len(wrapTo) != 2 {
		t.Fatalf("PlanRotationTargets: wrapTo=%d pending=%v", len(wrapTo), pend)
	}
	var aliceTarget WrapTarget
	for _, wt := range wrapTo {
		if wt.ID == "alice" {
			aliceTarget = wt
		}
	}
	if aliceTarget.KeyVersion != 2 || aliceTarget.HeadHash != bhA2 || !bytes.Equal(aliceTarget.PublicKey, cr.UpdatedDevice.AccountKey.PublicKey()) {
		t.Fatalf("bundle-successor rule failed: got v%d head %x, want v2 head %x", aliceTarget.KeyVersion, aliceTarget.HeadHash[:4], bhA2[:4])
	}

	// Bob seals g1 v2 seed to aliceTarget (v2); pre-recovery account key v1 CANNOT open it (P2 L1523-1525).
	gk2, _ := NewKeyPair()
	g2WrapToAlice, err := SealSeedV2(tOrg, "group", "g1", 2, "account", "alice", aliceTarget.KeyVersion, aliceTarget.PublicKey, gk2.Seed())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSeedV2(tOrg, "group", "g1", 2, "account", "alice", 2, dev1.AccountKey, g2WrapToAlice); err == nil {
		t.Fatal("pre-recovery account key opened replacement group key")
	}
	if gotSeed, err := OpenSeedV2(tOrg, "group", "g1", 2, "account", "alice", 2, cr.UpdatedDevice.AccountKey, g2WrapToAlice); err != nil || !bytes.Equal(gotSeed, gk2.Seed()) {
		t.Fatalf("post-recovery account key couldn't open replacement group key: %v", err)
	}

	// Commit g1 v2 (reaching alice v2), check RecoveryPending: g1 cleared, cal-g STILL pending!
	g1Prev, _ := EncodeHashes(g1h)
	holdersG2 := mustList(bindB(s2b("account"), s2b("alice"), bhA2[:], s2b("no")), bindB(s2b("account"), s2b("bob"), bhB[:], s2b("no")))
	gRec2, _ := NewRecord(TypeChain, tOrg, s2b("group"), s2b("g1"), encInt(2), encInt(2), g1Prev, s2b("rotate"), gk2.PublicKey(), holdersG2, emptyList, nil, rHead[:])
	gRec2, _ = bobDev.signDevice(gRec2)
	gChain2 := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "g1", Dir: dir, Authority: roster}, []Record{gRec1, gRec2})
	pg, pc = RecoveryPending("alice", 2, bcA2, map[string]*KeyChain{"g1": gChain2}, map[string]*KeyChain{"cal-g": calChain1})
	if len(pg) != 0 || !slices.Equal(pc, []string{"cal-g"}) {
		t.Fatalf("RecoveryPending after g1 rotate: groups=%v cals=%v", pg, pc)
	}

	// Rotate cal-g to v2 (wrapping to g1 v2 and alice v2) -> RecoveryPending clears completely!
	ck2, _ := NewCalendarKey("cal-g", 2)
	g2h := gRec2.Hash()
	c1Prev, _ := EncodeHashes(cRec1.Hash())
	holdersC2 := mustList(bindB(s2b("account"), s2b("alice"), bhA2[:], s2b("no")), bindB(s2b("group"), s2b("g1"), g2h[:], s2b("no")))
	cRec2, _ := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-g"), encInt(2), encInt(2), c1Prev, s2b("rotate"), ck2.PublicKey(), holdersC2, emptyList, grHead[:], nil)
	cRec2, _ = cr.UpdatedDevice.signDevice(cRec2)
	calChain2 := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-g", Owner: "alice", Dir: dir, Authority: grantChain, Rosters: map[string]*AuthChain{"g1": roster}}, []Record{cRec1, cRec2})
	pg, pc = RecoveryPending("alice", 2, bcA2, map[string]*KeyChain{"g1": gChain2}, map[string]*KeyChain{"cal-g": calChain2})
	if len(pg) != 0 || len(pc) != 0 {
		t.Fatalf("RecoveryPending after all rotations: groups=%v cals=%v", pg, pc)
	}
	if ChainDueV2(ChainDueIn{Chain: calChain2, Dir: dir, GroupChains: map[string]*KeyChain{"g1": gChain2}, SelfAccount: "alice"}) {
		t.Fatal("cal-g still due after rotating to v2")
	}
	if OwnerKeyReplaced(calChain2, dir) {
		t.Fatal("the owner's key still counts as replaced after rotating to v2")
	}

	// Pre-recovery calendar key and inbox key open no newly written event or newly received envelope (P2 L1520-1521).
	newEventPart, err := ck2.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Provenance: "client"}, "uid-new", []byte("secret-after-recovery"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ck1.OpenV2(tOrg, newEventPart, "uid-new", nil); err == nil {
		t.Fatal("pre-recovery calendar key opened newly written event")
	}
	envRec, envCT, err := SealEnvelope(Envelope{
		Org: tOrg, SenderAccount: "bob", SenderBundleHash: bhB[:], RecipientAccount: "alice",
		Method: "REQUEST", UID: "uid-env", Sequence: 1, DTStamp: "20261207T010000Z",
		Provenance: "client", SkeletonHash: SkeletonHash([]byte("skel")), MessageID: "m1",
	}, 2, cr.UpdatedDevice.InboxKey.PublicKey(), []byte("invite-after-recovery"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenEnvelope(dev1.InboxKey, envRec, envCT); err == nil {
		t.Fatal("pre-recovery inbox key opened newly received envelope")
	}
	if got, err := OpenEnvelope(cr.UpdatedDevice.InboxKey, envRec, envCT); err != nil || string(got) != "invite-after-recovery" {
		t.Fatalf("post-recovery inbox key couldn't open envelope: %v", err)
	}
}

func TestV2LifecycleResetAndDevicelessRecovery(t *testing.T) {
	// 1. First verified client after a web enrollment makes identity key v2 (P2 L1514-1515).
	ws, webRes, err := EnrollWeb(WebEnrollIn{
		Org: tOrg, Account: "webup", Email: "webup@example.com",
		RecoverySlotID: "slot-wrec", PersonalCalendarID: "cal-w", DefaultTaskListID: "cal-wt",
	})
	if err != nil {
		t.Fatal(err)
	}
	bcW1 := VerifyBundles(tOrg, "webup", []Record{webRes.Bundle})
	dcW1 := VerifyDeviceChain(tOrg, "webup", bcW1.Identities, nil)
	scW1 := VerifySlotChain(tOrg, "webup", bcW1.Identities, dcW1, []Record{webRes.Slots[0].Descriptor})

	upRes, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: "webup", Email: "webup@example.com",
		NewDeviceID: "w1", NewClientKind: "bridge", NewDeviceSlotID: "slot-w1",
		KeepSlots:     []Slot{webRes.Slots[0].Slot}, // re-sign kept recovery slot
		OldAccountVer: 1, OldAccountKey: ws.AccountKey,
		Bundles: bcW1, Devices: dcW1, Slots: scW1,
		ExtraIdentityCutoffs: []Cutoff{
			{ChainID: ChainID("calendar", "cal-w"), Head: webRes.PersonalCalendar.CreateRecord.Hash(), Current: true},
			{ChainID: ChainID("pins", "webup"), Head: webRes.PinsRecord.Hash(), Current: true},
		},
	})
	if err != nil {
		t.Fatalf("ResetIdentity(after web enrollment): %v", err)
	}
	if upRes.Device.IdentityVer != 2 || upRes.Device.AccountVer != 2 || upRes.PreviousKey == nil {
		t.Fatalf("unexpected upgrade versions: id=%d acct=%d prev=%v", upRes.Device.IdentityVer, upRes.Device.AccountVer, upRes.PreviousKey != nil)
	}
	bcW2 := VerifyBundles(tOrg, "webup", []Record{webRes.Bundle, roundTripRecord(t, upRes.Bundle)})
	dcW2 := VerifyDeviceChain(tOrg, "webup", bcW2.Identities, upRes.DeviceRecords)
	scW2 := VerifySlotChain(tOrg, "webup", bcW2.Identities, dcW2, append([]Record{webRes.Slots[0].Descriptor}, upRes.SlotRecords...))
	if len(bcW2.Refused) != 0 || !bcW2.KeyChange || len(dcW2.Refused) != 0 || len(scW2.Refused) != 0 || len(dcW2.Devices) != 1 || len(scW2.Slots) != 2 {
		t.Fatalf("web upgrade verification failed: bcRef=%v kc=%v dcRef=%v scRef=%v", bcW2.Refused, bcW2.KeyChange, dcW2.Refused, scW2.Refused)
	}
	// Web-enrolled pins #1 stays PinFull because the reset bundle's cutoffs named its head.
	if _, pRef := VerifyPinChain(tOrg, "webup", &Account{Bundles: bcW2, Devices: dcW2}, []Record{webRes.PinsRecord}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, ws.AccountKey, 1, webRes.PinsSealed)
	}, newMemPinChains()); len(pRef) != 0 {
		t.Fatalf("web pins #1 refused after upgrade: %v", pRef)
	}

	// 2. Device-less recovery with no surviving device (P2 L1537-1547, L1568-1573).
	lostDev, res1, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "lost1", ClientKind: "bridge",
		DeviceSlotID: "slot-lost1", RecoverySlotID: "slot-rec1",
		PersonalCalendarID: "cal-a", DefaultTaskListID: "cal-at",
	})
	if err != nil {
		t.Fatal(err)
	}
	bobDev, bobRes, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "bob", Email: "bob@example.com",
		DeviceID: "b1", ClientKind: "android",
		DeviceSlotID: "slot-b1", RecoverySlotID: "slot-brec",
		PersonalCalendarID: "cal-b", DefaultTaskListID: "cal-bt",
	})
	if err != nil {
		t.Fatal(err)
	}
	bcA1 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle})
	dcA1 := VerifyDeviceChain(tOrg, "alice", bcA1.Identities, []Record{*res1.DeviceRecord})
	scA1 := VerifySlotChain(tOrg, "alice", bcA1.Identities, dcA1, []Record{res1.Slots[0].Descriptor, res1.Slots[1].Descriptor})
	bcB := VerifyBundles(tOrg, "bob", []Record{bobRes.Bundle})
	dcB := VerifyDeviceChain(tOrg, "bob", bcB.Identities, []Record{*bobRes.DeviceRecord})

	// Alice pins bob + sets event-calendar before losing lost1.
	evBob := HeadEvidence(ChainID("bundle", "bob"), bobRes.Bundle)
	bobBH := bobRes.Bundle.Hash()
	bobBHList, _ := EncodeHashes(bobBH)
	pinDelta2 := PinPayload{
		Changes: []PinChange{
			{Key: PinKey(PinContact, s2b("bob"), encInt(1), bobDev.IdentitySign.Public().Bytes()), Op: "set", Value: bobBHList, Evidence: [][32]byte{evBob.Hash()}},
			{Key: PinKey(PinEventCalendar, s2b("bob"), s2b("uid-1")), Op: "set", Value: s2b("cal-a")},
		},
		Evidence: []PinEvidence{evBob},
	}
	pin2Plain, _ := pinDelta2.Encode()
	pin2Sealed, _, _ := SealPins(lostDev.AccountKey.PublicKey(), tOrg, "alice", 1, 2, pin2Plain)
	ph1, _ := EncodeHashes(res1.PinsRecord.Hash())
	pin2Rec, _ := NewRecord(TypePins, tOrg, s2b("alice"), encInt(2), ph1, sum(pin2Sealed))
	pin2Rec, _ = lostDev.signDevice(pin2Rec)

	memChains := newMemPinChains()
	memChains.add(ChainID("bundle", "bob"), bobRes.Bundle)
	pinSealedMap := map[[32]byte][]byte{res1.PinsRecord.Hash(): res1.PinsSealed, pin2Rec.Hash(): pin2Sealed}
	pinStates1, pRef1 := VerifyPinChain(tOrg, "alice", &Account{Bundles: bcA1, Devices: dcA1}, []Record{res1.PinsRecord, pin2Rec}, func(r Record) (*PinPayload, error) {
		return OpenPins(r, lostDev.AccountKey, 1, pinSealedMap[r.Hash()])
	}, memChains)
	if len(pRef1) != 0 {
		t.Fatalf("pre-recovery pins refused: %v", pRef1)
	}
	prePinState := pinStates1[pin2Rec.Hash()]
	if ct := prePinState.Contact("bob"); ct.Blocked || ct.Active == nil {
		t.Fatalf("bob should be active before recovery: %+v", ct)
	}

	// Shared calendar created by lost1 before recovery (tests reset continuity, P2 L1568-1569).
	gr1, _ := NewRecord(TypeGrant, tOrg, s2b("cal-shared"), encInt(1), emptyList, s2b("grant"), s2b("account"), s2b("bob"), s2b("editor"), nil, emptyList, emptyList)
	gr1, _ = lostDev.signDevice(gr1)
	ck1, _ := NewCalendarKey("cal-shared", 1)
	bhA1 := res1.Bundle.Hash()
	gr1h := gr1.Hash()
	c1Holders := mustList(bindB(s2b("account"), s2b("alice"), bhA1[:], s2b("no")), bindB(s2b("account"), s2b("bob"), bobBH[:], s2b("no")))
	cRec1, _ := NewRecord(TypeChain, tOrg, s2b("calendar"), s2b("cal-shared"), encInt(1), encInt(1), emptyList, s2b("create"), ck1.PublicKey(), c1Holders, emptyList, gr1h[:], nil)
	cRec1, _ = lostDev.signDevice(cRec1)

	// Safety: ResetIdentity refuses keeping a lost device's slot.
	if _, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		NewDeviceID: "new1", NewClientKind: "android", NewDeviceSlotID: "slot-new1", NewRecoverySlotID: "slot-rec2",
		KeepSlots:     []Slot{res1.Slots[0].Slot}, // device slot!
		OldAccountVer: 1, OldAccountKey: lostDev.AccountKey,
		Bundles: bcA1, Devices: dcA1, Slots: scA1,
		DeviceRevokeCutoffs: map[string][]Cutoff{"lost1": {{ChainID: ChainID("pins", "alice"), Head: pin2Rec.Hash(), Current: true}}},
	}); err == nil {
		t.Fatal("ResetIdentity allowed keeping an old device slot")
	}

	// Recover on new verified device "new1" with recovery code only.
	recSlotKP, err := OpenSlotV2(tOrg, "alice", "slot-rec1", SlotRecovery, res1.RecoverySecret, res1.Slots[1].Wrapped)
	if err != nil {
		t.Fatal(err)
	}
	recoveredAcct1, err := OpenAccountFromSlotV2(tOrg, "alice", recSlotKP, SlotRecovery, "slot-rec1", res1.Slots[1].AccountWrap, res1.Slots[1].AccountWrapBytes, true, &Account{Bundles: bcA1, Devices: dcA1})
	if err != nil {
		t.Fatal(err)
	}
	recRes, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		NewDeviceID: "new1", NewClientKind: "android", NewDeviceSlotID: "slot-new1", NewRecoverySlotID: "slot-rec2",
		OldAccountVer: 1, OldAccountKey: recoveredAcct1,
		Bundles: bcA1, Devices: dcA1, Slots: scA1,
		DeviceRevokeCutoffs: map[string][]Cutoff{
			"lost1": {
				{ChainID: ChainID("slot", "alice"), Head: scA1.Heads[0], Current: true},
				{ChainID: ChainID("pins", "alice"), Head: pin2Rec.Hash(), Current: true},
				{ChainID: ChainID("grant", "cal-shared"), Head: gr1.Hash(), Current: true},
				{ChainID: ChainID("calendar", "cal-shared"), Head: cRec1.Hash(), Current: true},
			},
		},
		PinState: prePinState, PinParents: [][32]byte{pin2Rec.Hash()}, NextPinSeq: 3,
		Memberships: AccountMemberships{Calendars: map[string]string{"cal-shared": "owner"}},
	})
	if err != nil {
		t.Fatalf("ResetIdentity(deviceless recovery): %v", err)
	}

	// Verify atomic batch: bundles, device chain (lost1 revoked, new1 added), slot chain (slot-lost1 gone).
	bcA2 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, roundTripRecord(t, recRes.Bundle)})
	dcA2 := VerifyDeviceChain(tOrg, "alice", bcA2.Identities, append([]Record{*res1.DeviceRecord}, recRes.DeviceRecords...))
	scA2 := VerifySlotChain(tOrg, "alice", bcA2.Identities, dcA2, append([]Record{res1.Slots[0].Descriptor, res1.Slots[1].Descriptor}, recRes.SlotRecords...))
	if len(bcA2.Refused) != 0 || !bcA2.KeyChange || len(dcA2.Refused) != 0 || len(scA2.Refused) != 0 {
		t.Fatalf("post-recovery chains: bcRef=%v kc=%v dcRef=%v scRef=%v", bcA2.Refused, bcA2.KeyChange, dcA2.Refused, scA2.Refused)
	}
	if _, live := dcA2.Devices["lost1"]; live {
		t.Fatal("lost1 still live after device-less recovery")
	}
	if _, exists := scA2.Slots["slot-lost1"]; exists {
		t.Fatal("slot-lost1 still in slot chain after device-less recovery")
	}
	acctA2 := &Account{Bundles: bcA2, Devices: dcA2}
	// Lost device CANNOT open any new account wrap or new inbox key (P2 L1570-1573).
	for _, w := range recRes.AccountWraps {
		if w.SlotID == "slot-lost1" {
			t.Fatal("wrapped new account key to lost device slot")
		}
		if _, err := OpenAccountFromSlotV2(tOrg, "alice", lostDev.DeviceXWing, SlotDevice, w.SlotID, w.Record, w.Ciphertext, true, acctA2); err == nil {
			t.Fatal("lost device opened post-recovery account key")
		}
	}
	if _, err := OpenInboxKeyV2(tOrg, "alice", 2, 2, lostDev.AccountKey, recRes.InboxWrap, acctA2); err == nil {
		t.Fatal("lost device's old account key opened post-recovery inbox key")
	}

	// Reset continuity (P2 L1568-1569): a new joiner verifies cal-shared including lost1's pre-cutoff records!
	dir2 := Directory{"alice": acctA2, "bob": {Bundles: bcB, Devices: dcB}}
	grantAfter := VerifyGrants(tOrg, Grants{Calendar: "cal-shared", Owner: "alice", Dir: dir2}, []Record{gr1})
	calAfter := VerifyKeyChain(tOrg, KeyChainIn{Scope: "calendar", ID: "cal-shared", Owner: "alice", Dir: dir2, Authority: grantAfter}, []Record{cRec1})
	if len(grantAfter.Refused) != 0 || len(calAfter.Refused) != 0 || calAfter.Untrusted[1] {
		t.Fatalf("reset continuity broken: grantRef=%v calRef=%v untrusted=%v", grantAfter.Refused, calAfter.Refused, calAfter.Untrusted)
	}

	// Replay pins chain including recovery deltas (P2 L1538-1547):
	// default-calendar and event-calendar are UNSET, and bob is BLOCKED -> listed as pending in rotation!
	allPinRecs := append([]Record{res1.PinsRecord, pin2Rec}, recRes.PinRecords...)
	for i, pr := range recRes.PinRecords {
		pinSealedMap[pr.Hash()] = recRes.PinSealed[i]
	}
	pinAcctVer := map[[32]byte]uint64{res1.PinsRecord.Hash(): 1, pin2Rec.Hash(): 1}
	pinKeyMap := map[uint64]*KeyPair{1: lostDev.AccountKey, 2: recRes.Device.AccountKey}
	for _, pr := range recRes.PinRecords {
		pinAcctVer[pr.Hash()] = 2
	}
	pinStates2, pRef2 := VerifyPinChain(tOrg, "alice", acctA2, allPinRecs, func(r Record) (*PinPayload, error) {
		v := pinAcctVer[r.Hash()]
		return OpenPins(r, pinKeyMap[v], v, pinSealedMap[r.Hash()])
	}, memChains)
	if len(pRef2) != 0 {
		t.Fatalf("recovery pins chain refused: %v", pRef2)
	}
	lastPinHash := recRes.PinRecords[len(recRes.PinRecords)-1].Hash()
	postPinState := pinStates2[lastPinHash]
	if _, ok := postPinState.DefaultCalendar("alice"); ok {
		t.Fatal("default-calendar must be unset after device-less recovery")
	}
	if _, ok := postPinState.EventCalendar("bob", "uid-1"); ok {
		t.Fatal("event-calendar must be unset after device-less recovery")
	}
	if ct := postPinState.Contact("bob"); !ct.Blocked || ct.Active != nil {
		t.Fatalf("bob must be blocked after device-less recovery: %+v", ct)
	}
	// Rotation by recovering client lists bob as PENDING (no wrap to bob's retired/unconfirmed key, P2 L1543-1545).
	wrapTo, pend := PlanRotationTargets("alice", []string{"alice", "bob"}, nil, dir2, postPinState, nil)
	if len(wrapTo) != 1 || wrapTo[0].ID != "alice" || len(pend) != 1 || pend[0].ID != "bob" {
		t.Fatalf("post-recovery rotation targets: wrapTo=%+v pending=%+v", wrapTo, pend)
	}

	// 3. Full encryption reset (OldAccountKey == nil): requires NewRecoverySlotID, creates no PreviousKey.
	if _, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		NewDeviceID: "fresh1", NewClientKind: "ios", NewDeviceSlotID: "slot-fresh1",
		Bundles: bcA2, Devices: dcA2, Slots: scA2,
		DeviceRevokeCutoffs: map[string][]Cutoff{"new1": {{ChainID: ChainID("slot", "alice"), Head: scA2.Heads[0], Current: true}}},
	}); err == nil {
		t.Fatal("full reset succeeded without NewRecoverySlotID")
	}
	fullRes, err := ResetIdentity(ResetIdentityIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		NewDeviceID: "fresh1", NewClientKind: "ios", NewDeviceSlotID: "slot-fresh1", NewRecoverySlotID: "slot-frec",
		Bundles: bcA2, Devices: dcA2, Slots: scA2,
		DeviceRevokeCutoffs: map[string][]Cutoff{"new1": {{ChainID: ChainID("slot", "alice"), Head: scA2.Heads[0], Current: true}}},
	})
	if err != nil {
		t.Fatalf("ResetIdentity(full reset): %v", err)
	}
	if fullRes.PreviousKey != nil || fullRes.Device.IdentityVer != 3 || fullRes.Device.AccountVer != 3 {
		t.Fatalf("full reset result unexpected: prev=%v id=%d acct=%d", fullRes.PreviousKey, fullRes.Device.IdentityVer, fullRes.Device.AccountVer)
	}
	bcA3 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, recRes.Bundle, fullRes.Bundle})
	dcA3 := VerifyDeviceChain(tOrg, "alice", bcA3.Identities, append(append([]Record{*res1.DeviceRecord}, recRes.DeviceRecords...), fullRes.DeviceRecords...))
	if len(bcA3.Refused) != 0 || len(dcA3.Refused) != 0 || len(dcA3.Devices) != 1 {
		t.Fatalf("full reset chains failed: bcRef=%v dcRef=%v devs=%d", bcA3.Refused, dcA3.Refused, len(dcA3.Devices))
	}
}

func TestV2LifecycleTrafficAlerts(t *testing.T) {
	dev1, res1, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "alice", Email: "alice@example.com",
		DeviceID: "a1", ClientKind: "bridge",
		DeviceSlotID: "slot-a1", RecoverySlotID: "slot-rec",
		PersonalCalendarID: "cal-a", DefaultTaskListID: "cal-at",
	})
	if err != nil {
		t.Fatal(err)
	}
	bobDev, bobRes, err := EnrollVerified(VerifiedEnrollIn{
		Org: tOrg, Account: "bob", Email: "bob@example.com",
		DeviceID: "b1", ClientKind: "android",
		DeviceSlotID: "slot-b1", RecoverySlotID: "slot-brec",
		PersonalCalendarID: "cal-b", DefaultTaskListID: "cal-bt",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := VerifyBundles(tOrg, "alice", []Record{res1.Bundle})
	dc := VerifyDeviceChain(tOrg, "alice", bc.Identities, []Record{*res1.DeviceRecord})
	knownB := map[[32]byte]bool{res1.Bundle.Hash(): true}
	knownD := map[[32]byte]bool{res1.DeviceRecord.Hash(): true}

	if alerts := CheckOwnSync(knownB, knownD, bc, dc); len(alerts) != 0 {
		t.Fatalf("unexpected alerts on known sync: %+v", alerts)
	}

	// Syncing a new bundle and device add not created by this device raises alerts (P2 L1548-1550).
	d2X, _ := NewKeyPair()
	d2S, _ := hybridsig.Generate()
	dev2Rec, _ := makeDeviceAdd(tOrg, "alice", 2, [][32]byte{res1.DeviceRecord.Hash()}, Device{
		ID: "a2", Kind: "ios", XWing: d2X.PublicKey(), Signing: d2S.Public().Bytes(),
	}, dev1.devRef(), dev1.DeviceSign)
	d2h := dev2Rec.Hash()
	b2Rec, _ := buildBundle(tOrg, "alice", "alice@example.com", 2, [][32]byte{res1.Bundle.Hash()},
		1, dev1.IdentitySign.Public().Bytes(), 1, dev1.AccountKey.PublicKey(), 1, dev1.InboxKey.PublicKey(),
		d2h[:], res1.Bundle.Field("slot chain head hash"), nil, dev1.idRef(), dev1.IdentitySign, nil, nil)
	bc2 := VerifyBundles(tOrg, "alice", []Record{res1.Bundle, b2Rec})
	dc2 := VerifyDeviceChain(tOrg, "alice", bc2.Identities, []Record{*res1.DeviceRecord, dev2Rec})
	alerts := CheckOwnSync(knownB, knownD, bc2, dc2)
	kinds := map[string]bool{}
	for _, a := range alerts {
		kinds[a.Kind] = true
	}
	if !kinds["unexpected-bundle"] || !kinds["device-added"] {
		t.Fatalf("expected unexpected-bundle and device-added alerts, got %+v", alerts)
	}

	// CheckIncomingWrap: valid wrap passes; wrap naming bob's bundle or wrong version raises ErrTrafficAlert.
	bhA, bhB := res1.Bundle.Hash(), bobRes.Bundle.Hash()
	goodWrap, _ := NewRecord(TypeWrap, tOrg, s2b("calendar"), s2b("c1"), encInt(1), s2b("account"), s2b("alice"), encInt(1), bhA[:], sum([]byte("ct")))
	if err := CheckIncomingWrap(goodWrap, "alice", bc); err != nil {
		t.Fatalf("CheckIncomingWrap valid: %v", err)
	}
	badBundleWrap, _ := NewRecord(TypeWrap, tOrg, s2b("calendar"), s2b("c1"), encInt(1), s2b("account"), s2b("alice"), encInt(1), bhB[:], sum([]byte("ct")))
	if !errors.Is(CheckIncomingWrap(badBundleWrap, "alice", bc), ErrTrafficAlert) {
		t.Fatal("CheckIncomingWrap accepted foreign bundle hash")
	}
	badVerWrap, _ := NewRecord(TypeWrap, tOrg, s2b("calendar"), s2b("c1"), encInt(1), s2b("account"), s2b("alice"), encInt(2), bhA[:], sum([]byte("ct")))
	if !errors.Is(CheckIncomingWrap(badVerWrap, "alice", bc), ErrTrafficAlert) {
		t.Fatal("CheckIncomingWrap accepted mismatched account key version")
	}

	// CheckIncomingEnvelope: valid inbox key passes, skeleton-only passes, foreign inbox key raises ErrTrafficAlert.
	goodEnv, _, err := SealEnvelope(Envelope{
		Org: tOrg, SenderAccount: "bob", SenderBundleHash: bhB[:], RecipientAccount: "alice",
		Method: "REQUEST", UID: "u1", Sequence: 1, DTStamp: "20261207T010000Z",
		Provenance: "client", SkeletonHash: SkeletonHash([]byte("s")), MessageID: "m1",
	}, 1, dev1.InboxKey.PublicKey(), []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckIncomingEnvelope(goodEnv, "alice", bc); err != nil {
		t.Fatalf("CheckIncomingEnvelope valid: %v", err)
	}
	skelEnv, err := (Envelope{
		Org: tOrg, SenderAccount: "bob", SenderBundleHash: bhB[:], RecipientAccount: "alice",
		Method: "REQUEST", UID: "u2", Sequence: 1, DTStamp: "20261207T010000Z",
		Provenance: "client", SkeletonHash: SkeletonHash([]byte("s")), MessageID: "m2",
	}).Record(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckIncomingEnvelope(skelEnv, "alice", bc); err != nil {
		t.Fatalf("CheckIncomingEnvelope skeleton-only: %v", err)
	}
	badEnv, _, _ := SealEnvelope(Envelope{
		Org: tOrg, SenderAccount: "bob", SenderBundleHash: bhB[:], RecipientAccount: "alice",
		Method: "REQUEST", UID: "u3", Sequence: 1, DTStamp: "20261207T010000Z",
		Provenance: "client", SkeletonHash: SkeletonHash([]byte("s")), MessageID: "m3",
	}, 1, bobDev.InboxKey.PublicKey(), []byte("wrong-recipient-inbox"))
	if !errors.Is(CheckIncomingEnvelope(badEnv, "alice", bc), ErrTrafficAlert) {
		t.Fatal("CheckIncomingEnvelope accepted foreign inbox key fingerprint")
	}
}
