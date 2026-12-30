package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/resource"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func v2Skel(uid string, extra ...string) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\n")
	b.WriteString("BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261206T090000Z\r\nDTEND:20261206T100000Z\r\n")
	for _, line := range extra {
		b.WriteString(line + "\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return []byte(b.String())
}

func v2RecurringSkel(uid string, overrides int) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\n")
	b.WriteString("BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261206T090000Z\r\nDTEND:20261206T100000Z\r\nRRULE:FREQ=DAILY;COUNT=365\r\nEND:VEVENT\r\n")
	for i := range overrides {
		day := 1 + (i % 28)
		month := 1 + (i / 28)
		fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:%s\r\nRECURRENCE-ID:2027%02d%02dT090000Z\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:2027%02d%02dT110000Z\r\nDTEND:2027%02d%02dT120000Z\r\nEND:VEVENT\r\n",
			uid, month, day, month, day, month, day)
	}
	b.WriteString("END:VCALENDAR\r\n")
	return []byte(b.String())
}

func mustKCP2(t *testing.T, parts ...contentkey.PartV2) []byte {
	t.Helper()
	b, err := contentkey.EncodePartsV2(parts)
	if err != nil {
		t.Fatalf("EncodePartsV2: %v", err)
	}
	return b
}

var keySeq atomic.Uint32

func mustHybridKey(t *testing.T) *hybridsig.PrivateKey {
	t.Helper()
	n := byte(keySeq.Add(1))
	k, err := hybridsig.FromSeeds(bytes.Repeat([]byte{n}, 32), bytes.Repeat([]byte{n ^ 0xff}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func hb(h [32]byte) []byte { return h[:] }

func mustKemPub(t *testing.T, seed byte) []byte {
	t.Helper()
	kp, err := contentkey.KeyPairFromSeed(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return kp.PublicKey()
}

func mustSignRec(t *testing.T, typ, scope string, ref contentkey.SignerRef, key *hybridsig.PrivateKey, fields ...[]byte) (contentkey.Record, []byte) {
	t.Helper()
	r, err := contentkey.NewRecord(typ, scope, fields...)
	if err != nil {
		t.Fatalf("NewRecord(%s): %v", typ, err)
	}
	if err := r.Sign(ref, key); err != nil {
		t.Fatalf("Sign(%s): %v", typ, err)
	}
	return r, r.Encode()
}

func emptyV2List(t *testing.T) []byte {
	t.Helper()
	b, err := contentkey.EncodeHashes()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func hashList(t *testing.T, hs ...[32]byte) []byte {
	t.Helper()
	b, err := contentkey.EncodeHashes(hs...)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func cutoffList(t *testing.T, cs ...contentkey.Cutoff) []byte {
	t.Helper()
	b, err := contentkey.EncodeCutoffs(cs...)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// testMeta is a well-formed calendar-level part (EE3) under version 1 of a test key.
func testMeta(t *testing.T, calID string) []byte {
	t.Helper()
	ck, err := contentkey.CalendarKeyFromSeed(calID, 1, bytes.Repeat([]byte{0x31}, 32))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ck.SealCalendarMeta(string(store.DefaultOrg), "name", "")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sum32(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func bindFields(fs ...[]byte) []byte {
	// EE20 tuple encoding (4-byte big-endian length prefix per field).
	var out []byte
	for _, f := range fs {
		n := uint32(len(f))
		out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		out = append(out, f...)
	}
	return out
}

func bindList(elems ...[]byte) []byte {
	args := append([][]byte{[]byte(fmt.Sprintf("%d", len(elems)))}, elems...)
	return bindFields(args...)
}

func setupE2EEStore(t *testing.T) (store.Store, *store.User, *store.Calendar) {
	t.Helper()
	st := newTestStore(t)
	ctx := context.Background()
	st.RequireSealed(true)
	u := &store.User{ID: "u_alice", Username: "alice", Email: "alice@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cal := &store.Calendar{ID: "cal_alice", OwnerKind: "user", OwnerID: u.ID, Slug: "personal", Components: []string{"VEVENT", "VTODO"}}
	ik := mustHybridKey(t)
	pub := mustKemPub(t, 1)
	wrappedSeed := bytes.Repeat([]byte{0x42}, 64)
	bundleHash := sum32([]byte("bundle-alice"))
	wrapRec, wrapBytes := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, ik,
		[]byte("calendar"), []byte(cal.ID), []byte("1"), []byte("account"), []byte(u.ID), []byte("1"), bundleHash, sum32(wrappedSeed))
	_ = wrapRec
	holders := bindList(bindFields([]byte("account"), []byte(u.ID), bundleHash, []byte("no")))
	wraps := bindList(bindFields([]byte("1"), []byte("account"), []byte(u.ID), sum32(wrappedSeed)))
	_, chainBytes := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, ik,
		[]byte("calendar"), []byte(cal.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), pub, holders, wraps, nil, nil)
	if err := st.E2EE().CreateSealedCalendar(ctx, store.DefaultOrg, cal, testMeta(t, cal.ID), chainBytes, wrapBytes, wrappedSeed, 50); err != nil {
		t.Fatalf("CreateSealedCalendar: %v", err)
	}
	return st, u, cal
}

// EE1, EE3, EE4, M3: hosted mode refuses plaintext objects, v1 KCP1 payloads, bad skeletons
// carrying SUMMARY/CN/VALARM/EE3 sealed markers, plaintext outbox rows, and plaintext booking holds.
func TestHostedModeRefusesPlaintextAndBadSkeletons(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()

	// 1. Plaintext PutObject refused.
	plain := &store.CalendarObject{CalendarID: cal.ID, Name: "plain.ics", Component: "VEVENT", UID: "plain-1", Data: v2Skel("plain-1", "SUMMARY:Secret")}
	if _, err := st.Calendars().PutObject(ctx, plain, "", false, store.OwnerLimits{}); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext PutObject: got %v, want ErrPlaintextRefused", err)
	}

	// 2. Legacy v1 KCP1 part list refused in hosted mode AND single-tenant mode (EE4, Cleanup-1).
	v1Parts := []byte("KCP1\x00\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x00\x00\x04v1ct")
	v1Obj := &store.CalendarObject{CalendarID: cal.ID, Name: "v1.ics", Component: "VEVENT", UID: "v1-1", Data: v2Skel("v1-1"), Sealed: v1Parts}
	if _, err := st.Calendars().PutObject(ctx, v1Obj, "", false, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidParts) {
		t.Fatalf("KCP1 PutObject in hosted mode: got %v, want ErrInvalidParts", err)
	}
	st.RequireSealed(false)
	if _, err := st.Calendars().PutObject(ctx, v1Obj, "", false, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidParts) {
		t.Fatalf("KCP1 PutObject in single-tenant mode: got %v, want ErrInvalidParts", err)
	}
	st.RequireSealed(true)

	// 3. Bad skeletons carrying SUMMARY, CN, VALARM, or EE3 sealed markers refused (M3).
	kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ciphertext")})
	badSkeletons := map[string][]byte{
		"SUMMARY":          v2Skel("bad-1", "SUMMARY:Confidential"),
		"CN":               v2Skel("bad-2", `ATTENDEE;CN="Alice Secret";PARTSTAT=ACCEPTED:mailto:alice@example.com`),
		"VALARM":           v2Skel("bad-3", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM"),
		"X-KY-REPEAT-FROM": v2Skel("bad-4", "X-KY-REPEAT-FROM:20261206"),
		"X-KY-HABIT":       v2Skel("bad-5", "X-KY-HABIT:daily"),
		"X-KY-REF":         v2Skel("bad-6", "X-KY-REF:mail-123"),
	}
	for name, skel := range badSkeletons {
		obj := &store.CalendarObject{CalendarID: cal.ID, Name: name + ".ics", Component: "VEVENT", UID: "uid-" + name, Data: skel, Sealed: kcp2}
		if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, obj, "", false, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidSkeleton) {
			t.Errorf("bad skeleton %s: got %v, want ErrInvalidSkeleton", name, err)
		}
	}

	// 4. Valid KCP2 + EE3 skeleton succeeds and reads back raw without server decryption.
	good := &store.CalendarObject{CalendarID: cal.ID, Name: "good.ics", Component: "VEVENT", UID: "good-1", Data: v2Skel("good-1", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@example.com"), Sealed: kcp2}
	created, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, good, "", true, nil, store.OwnerLimits{})
	if err != nil || !created || good.PartsVersion != 1 {
		t.Fatalf("good PutSealedObject: created=%v pv=%d err=%v", created, good.PartsVersion, err)
	}
	got, err := st.E2EE().GetSealedObject(ctx, store.DefaultOrg, cal.ID, "good.ics")
	if err != nil || !bytes.Equal(got.Sealed, kcp2) || got.PartsVersion != 1 {
		t.Fatalf("GetSealedObject: %+v err=%v", got, err)
	}

	// 5. Explicit SkeletonOnly with valid EE3 skeleton accepted; with SUMMARY refused.
	skelOnlyGood := &store.CalendarObject{CalendarID: cal.ID, Name: "ooo.ics", Component: "VEVENT", UID: "ooo-1", Data: v2Skel("ooo-1", "X-KYCALENDAR-OUT-OF-OFFICE:1"), SkeletonOnly: true}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, skelOnlyGood, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("SkeletonOnly valid: %v", err)
	}
	skelOnlyBad := &store.CalendarObject{CalendarID: cal.ID, Name: "ooo-bad.ics", Component: "VEVENT", UID: "ooo-2", Data: v2Skel("ooo-2", "SUMMARY:On vacation"), SkeletonOnly: true}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, skelOnlyBad, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidSkeleton) {
		t.Fatalf("SkeletonOnly with SUMMARY: got %v, want ErrInvalidSkeleton", err)
	}

	// 6. Plaintext booking hold refused; sealed hold with Name/Note refused; a hold that isn't in
	// the browser-sealed shape refused (TestE2EEHostedBookingGuards takes a well-formed one).
	bt := &store.BookingType{ID: "bt_1", UserID: u.ID, Slug: "meet", Title: "30m", Zone: "UTC", CalendarID: cal.ID, Windows: "[]", Enabled: true, DurationMin: 30}
	if err := st.Bookings().CreateType(ctx, bt, 10); err != nil {
		t.Fatal(err)
	}
	noopCheck := func([][]byte, []*store.Booking) error { return nil }
	now := time.Now().Unix()
	plainHold := &store.Booking{ID: "bh_plain", TypeID: bt.ID, UserID: u.ID, Email: "v@ex.com", EmailHash: "h1", Name: "Visitor", Note: "Secret", ConfirmHash: "c1", ManageHash: "m1", CalendarID: cal.ID, ObjectName: "b1.ics", UID: "b-1", Start: now + 3600, End: now + 5400, ExpiresAt: now + 600}
	if err := st.Bookings().Hold(ctx, plainHold, now, now, now+7200, 5, noopCheck); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext Hold: got %v, want ErrPlaintextRefused", err)
	}
	mixedHold := *plainHold
	mixedHold.ID, mixedHold.SealedHold = "bh_mix", []byte("sealed-hold")
	if err := st.Bookings().Hold(ctx, &mixedHold, now, now, now+7200, 5, noopCheck); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("mixed Hold with plaintext Name/Note: got %v, want ErrPlaintextRefused", err)
	}
	sealedHold := *plainHold
	sealedHold.ID, sealedHold.Name, sealedHold.Note, sealedHold.SealedHold = "bh_ok", "", "", []byte("sealed-hold")
	if err := st.Bookings().Hold(ctx, &sealedHold, now, now, now+7200, 5, noopCheck); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("malformed sealed Hold: got %v, want ErrPlaintextRefused", err)
	}

	// 7. Plaintext outbox row refused; sealed outbox accepted, wiped on FinishOutbox & 24h PruneOutbox.
	plainOutbox := &store.OutboxMessage{ID: "ob_plain", DedupeKey: "dk-plain", SenderID: u.ID, Method: "REQUEST", Recipient: "bob@example.com", Body: v2Skel("m1", "SUMMARY:Leak")}
	if err := st.E2EE().SubmitSealedOutbox(ctx, store.DefaultOrg, plainOutbox, store.OwnerLimits{}); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext outbox: got %v, want ErrPlaintextRefused", err)
	}
	past := time.Now().UTC().Add(-time.Minute)
	sealedOutbox := &store.OutboxMessage{ID: "ob_ok", DedupeKey: "dk-ok", SenderID: u.ID, Method: "REQUEST", Recipient: "bob@example.com", Body: v2Skel("m2"), Sealed: []byte("sealed-env"), ExpiresAt: &past}
	if err := st.E2EE().SubmitSealedOutbox(ctx, store.DefaultOrg, sealedOutbox, store.OwnerLimits{}); err != nil {
		t.Fatalf("sealed outbox: %v", err)
	}
	if err := st.Calendars().PruneOutbox(ctx, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("PruneOutbox: %v", err)
	}
	due, err := st.Calendars().DueOutbox(ctx, time.Now().UTC().Add(time.Hour), 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("expired outbox should not be due: len=%d err=%v", len(due), err)
	}

	// 8. Subscribed calendar refuses plaintext replacement in hosted mode.
	subCal := &store.Calendar{ID: "cal_sub", OwnerKind: "user", OwnerID: u.ID, Slug: "feed", Name: ""}
	sub := &store.Subscription{URLSealed: "sealed-url", URLHost: "feed.example", NextCheckAt: time.Now().UTC()}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, subCal, sub, 50, 10); err != nil {
		t.Fatal(err)
	}
	if err := st.Calendars().ReplaceSubscriptionObjects(ctx, u.ID, subCal.ID, []*store.CalendarObject{
		{Name: "f1.ics", Component: "VEVENT", UID: "f-1", Data: v2Skel("f-1", "SUMMARY:Plain")},
	}, store.OwnerLimits{}, []byte("feed-key")); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext subscription replace: got %v, want ErrPlaintextRefused", err)
	}
	if err := st.Calendars().ReplaceSubscriptionObjects(ctx, u.ID, subCal.ID, []*store.CalendarObject{
		{Name: "f1.ics", Component: "VEVENT", UID: "f-1", Data: v2Skel("f-1"), Sealed: mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1,
			Ref: contentkey.RefWorker, KeyVersion: 1, WorkerKey: strings.Repeat("0a", 16), Provenance: "feed", Sealed: []byte("ct")})},
	}, store.OwnerLimits{}, []byte("feed-key")); err != nil {
		t.Fatalf("sealed subscription replace: %v", err)
	}
}

// EE16 & F11: stored-bytes quota counts len(skeleton)+len(sealed), recurring folded overrides stay
// writable under MaxObjectSize, and un-folded overrides with a big later patch exceed the bound.
func TestE2EEQuotasAndF11Bound(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()

	skel80 := v2RecurringSkel("rec-f11", 80)
	baseCT := bytes.Repeat([]byte{0xab}, 120<<10) // 120 KiB folded base
	partsBase := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: baseCT})
	obj := &store.CalendarObject{CalendarID: cal.ID, Name: "rec.ics", Component: "VEVENT", UID: "rec-f11", Data: skel80, Sealed: partsBase}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, obj, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("F11 folded 80-override base refused: %v", err)
	}
	// Stored bytes must equal len(skel80) + len(partsBase).
	usedMap, err := st.Users().StoredBytes(ctx, []string{u.ID})
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(len(skel80) + len(partsBase))
	if usedMap[u.ID] != wantBytes {
		t.Fatalf("stored bytes %d, want %d (len(skel)+len(sealed))", usedMap[u.ID], wantBytes)
	}

	// Quota refuses a write exceeding MaxBytes by stored bytes.
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "over.ics", Component: "VEVENT", UID: "over-1", Data: v2Skel("over-1"), Sealed: partsBase,
	}, "", true, nil, store.OwnerLimits{MaxBytes: wantBytes + 100}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("over stored-bytes quota: got %v, want ErrQuotaExceeded", err)
	}

	// Adding 5 new un-folded overrides with a 200 KiB patch exceeds MaxObjectSize (120K + 200K*6 > 1 MiB).
	skel85 := v2RecurringSkel("rec-f11", 85)
	bigPatch := bytes.Repeat([]byte{0xcd}, 200<<10)
	partsWithPatch := mustKCP2(t,
		contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: baseCT},
		contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 2, Ref: contentkey.RefWorker, KeyVersion: 1, WorkerKey: "0123456789abcdef0123456789abcdef", Provenance: "room", Label: "set LOCATION VEVENT", Sealed: bigPatch},
	)
	pv1 := obj.PartsVersion
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "rec.ics", Component: "VEVENT", UID: "rec-f11", Data: skel85, Sealed: partsWithPatch,
		WorkerKey: &store.WorkerWrap{ID: "0123456789abcdef0123456789abcdef", Version: 1, Wrapped: []byte("w")},
	}, obj.ETag, false, &pv1, store.OwnerLimits{}); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("un-folded big patch: got %v, want ErrObjectTooLarge", err)
	}

	// Folding all 85 overrides into a new base (seq 3) succeeds cleanly under MaxObjectSize (F11).
	foldedBase := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 3, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: baseCT})
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "rec.ics", Component: "VEVENT", UID: "rec-f11", Data: skel85, Sealed: foldedBase,
	}, obj.ETag, false, &pv1, store.OwnerLimits{}); err != nil {
		t.Fatalf("re-folded 85-override base refused: %v", err)
	}
	// Stale parts_version CAS is refused even with "*" ETag.
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "rec.ics", Component: "VEVENT", UID: "rec-f11", Data: skel85, Sealed: foldedBase,
	}, "*", false, &pv1, store.OwnerLimits{}); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale parts_version: got %v, want ErrPreconditionFailed", err)
	}
	// Direct oversize base > MaxObjectSize is refused.
	huge := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte{1}, calendar.MaxObjectSize)})
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "huge.ics", Component: "VEVENT", UID: "huge-1", Data: v2Skel("huge-1"), Sealed: huge,
	}, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("oversize base: got %v, want ErrObjectTooLarge", err)
	}
}

// EE9(1), EE9(2), EE13, EE18, Chain core items 2 & 4: sequence CAS, cutoff CAS, atomic
// device+pins CAS, atomic identity reset CAS, pre-commit device revocation, and rotate_required.
func TestE2EEChainsCASRevocationAndRotateRequired(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()

	ik1 := mustHybridKey(t)
	ik2 := mustHybridKey(t)
	dk1 := mustHybridKey(t)
	dk2 := mustHybridKey(t)

	// Device #1 add + atomic pins #1 update.
	dev1Rec, dev1Bytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, ik1,
		[]byte(u.ID), []byte("1"), emptyV2List(t), []byte("add"), []byte("dev1"), mustKemPub(t, 2), dk1.Public().Bytes(), []byte("bridge"), emptyV2List(t), emptyV2List(t))
	pins1Sealed := []byte("sealed-pins-1")
	pins1Rec, pins1Bytes := mustSignRec(t, contentkey.TypePins, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev1"}, dk1,
		[]byte(u.ID), []byte("1"), emptyV2List(t), sum32(pins1Sealed))

	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: dev1Bytes,
		PinsUpdate: &store.E2EEPinsUpdate{UserID: u.ID, Record: pins1Bytes, Sealed: pins1Sealed, AccountKeyVersion: 1},
	}); err != nil {
		t.Fatalf("device #1 + pins #1: %v", err)
	}
	// Duplicate seq #1 fails with ErrChainConflict.
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: dev1Bytes, RevokedDevices: []string{"ghost-a"},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("duplicate seq: got %v, want ErrChainConflict", err)
	}

	// Device #2 add; also test atomic rollback if pins update conflicts.
	dev2Rec, dev2Bytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev1"}, dk1,
		[]byte(u.ID), []byte("2"), hashList(t, dev1Rec.Hash()), []byte("add"), []byte("dev2"), mustKemPub(t, 3), dk2.Public().Bytes(), []byte("android"), emptyV2List(t), emptyV2List(t))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: dev2Bytes, RevokedDevices: []string{"ghost-b"},
		PinsUpdate: &store.E2EEPinsUpdate{UserID: u.ID, Record: pins1Bytes, Sealed: pins1Sealed, AccountKeyVersion: 1}, // stale seq 1!
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("conflicting atomic pins: got %v, want ErrChainConflict", err)
	}
	// Device #2 must NOT have committed when atomic pins failed!
	devs, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, "device", u.ID, 0, 10)
	if err != nil || len(devs) != 1 {
		t.Fatalf("device chain after rolled-back pins CAS: len=%d err=%v", len(devs), err)
	}
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: dev2Bytes, RevokedDevices: []string{"ghost-c"},
	}); err != nil {
		t.Fatalf("device #2: %v", err)
	}
	// Devices an append drops are recorded with it: never by a refused append, always by a
	// committed one.
	for id, want := range map[string]bool{"ghost-a": false, "ghost-b": false, "ghost-c": true} {
		if rev, err := st.E2EE().IsDeviceRevoked(ctx, store.DefaultOrg, u.ID, id); err != nil || rev != want {
			t.Fatalf("%s revoked=%v (%v), want %v", id, rev, err, want)
		}
	}

	// Pre-commit revocation: MarkDeviceRevoked persists even if revoke's cutoff CAS fails!
	if err := st.E2EE().MarkDeviceRevoked(ctx, store.DefaultOrg, u.ID, "dev1"); err != nil {
		t.Fatal(err)
	}
	staleHash := [32]byte{0x99}
	staleCutoffs := cutoffList(t, contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", cal.ID), Head: staleHash, Current: true})
	_, revokeStaleBytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev2"}, dk2,
		[]byte(u.ID), []byte("3"), hashList(t, dev2Rec.Hash()), []byte("revoke"), []byte("dev1"), nil, nil, nil, staleCutoffs, emptyV2List(t))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: revokeStaleBytes,
	}); !errors.Is(err, store.ErrCutoffStale) {
		t.Fatalf("stale yes cutoff: got %v, want ErrCutoffStale", err)
	}
	// dev1 is ALREADY marked revoked even though the revoke CAS failed (EE9(1))!
	if rev, err := st.E2EE().IsDeviceRevoked(ctx, store.DefaultOrg, u.ID, "dev1"); err != nil || !rev {
		t.Fatalf("IsDeviceRevoked(dev1): rev=%v err=%v", rev, err)
	}

	// Re-signed revoke with current calendar head commits cleanly.
	calRecs, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, "calendar", cal.ID, 0, 10)
	if err != nil || len(calRecs) != 1 {
		t.Fatalf("calendar chain: len=%d err=%v", len(calRecs), err)
	}
	var calHead [32]byte
	copy(calHead[:], calRecs[0].Hash)
	goodCutoffs := cutoffList(t, contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", cal.ID), Head: calHead, Current: true})
	revokeRec, revokeGoodBytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev2"}, dk2,
		[]byte(u.ID), []byte("3"), hashList(t, dev2Rec.Hash()), []byte("revoke"), []byte("dev1"), nil, nil, nil, goodCutoffs, emptyV2List(t))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "device", ScopeID: u.ID, Record: revokeGoodBytes,
	}); err != nil {
		t.Fatalf("current yes cutoff revoke: %v", err)
	}

	// Atomic identity reset (EE18): bundle #1 + slot #1 + device #4 (revoke dev2) + device #5 (add dev3).
	// First seed slot #1 and bundle #1 so pre-reset heads exist.
	slot1Rec, slot1Bytes := mustSignRec(t, contentkey.TypeSlot, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, ik1,
		[]byte(u.ID), []byte("slot-rec-1"), []byte("recovery"), mustKemPub(t, 4), []byte("1"), emptyV2List(t), []byte("add"), emptyV2List(t))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "slot", ScopeID: u.ID, Record: slot1Bytes,
	}); err != nil {
		t.Fatalf("slot #1: %v", err)
	}
	b1Rec, b1Bytes := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, ik1,
		[]byte(u.ID), []byte("alice@example.com"), []byte("1"), emptyV2List(t),
		[]byte("1"), ik1.Public().Bytes(), []byte("1"), mustKemPub(t, 5), []byte("1"), mustKemPub(t, 6),
		hb(revokeRec.Hash()), hb(slot1Rec.Hash()), emptyV2List(t))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "bundle", ScopeID: u.ID, Record: b1Bytes,
	}); err != nil {
		t.Fatalf("bundle #1: %v", err)
	}

	// Build reset batch: bundle #2 cutoffs name pre-reset device #3 and slot #1.
	dk3 := mustHybridKey(t)
	dev4Rec, dev4Bytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("4"), hashList(t, revokeRec.Hash()), []byte("add"), []byte("dev3"), mustKemPub(t, 7), dk3.Public().Bytes(), []byte("bridge"), emptyV2List(t), emptyV2List(t))
	slot2Rec, slot2Bytes := mustSignRec(t, contentkey.TypeSlot, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("slot-dev-3"), []byte("device"), mustKemPub(t, 8), []byte("2"), hashList(t, slot1Rec.Hash()), []byte("add"), emptyV2List(t))
	resetCutoffs := cutoffList(t,
		contentkey.Cutoff{ChainID: contentkey.ChainID("device", u.ID), Head: revokeRec.Hash(), Current: true},
		contentkey.Cutoff{ChainID: contentkey.ChainID("slot", u.ID), Head: slot1Rec.Hash(), Current: true},
	)
	_, b2Bytes := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("alice@example.com"), []byte("2"), hashList(t, b1Rec.Hash()),
		[]byte("2"), ik2.Public().Bytes(), []byte("2"), mustKemPub(t, 9), []byte("2"), mustKemPub(t, 10),
		hb(dev4Rec.Hash()), hb(slot2Rec.Hash()), resetCutoffs)

	// Stale pre-reset cutoff fails and commits nothing.
	badResetCutoffs := cutoffList(t, contentkey.Cutoff{ChainID: contentkey.ChainID("device", u.ID), Head: dev1Rec.Hash(), Current: true})
	_, b2BadBytes := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("alice@example.com"), []byte("2"), hashList(t, b1Rec.Hash()),
		[]byte("2"), ik2.Public().Bytes(), []byte("2"), mustKemPub(t, 9), []byte("2"), mustKemPub(t, 10),
		hb(dev4Rec.Hash()), hb(slot2Rec.Hash()), badResetCutoffs)
	if err := st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, u.ID, store.IdentityResetRequest{
		BundleRecord: b2BadBytes, DeviceRecords: [][]byte{dev4Bytes}, SlotRecords: [][]byte{slot2Bytes},
	}); !errors.Is(err, store.ErrCutoffStale) {
		t.Fatalf("stale reset cutoff: got %v, want ErrCutoffStale", err)
	}
	// Stale cutoff on a device revoke record inside the reset batch is also refused even when the
	// bundle's own cutoffs are current (EE18).
	dev4BadRevRec, dev4BadRevBytes := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("4"), hashList(t, revokeRec.Hash()), []byte("revoke"), []byte("dev2"), nil, nil, nil, badResetCutoffs, emptyV2List(t))
	_, b2DevBadBytes := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, ik2,
		[]byte(u.ID), []byte("alice@example.com"), []byte("2"), hashList(t, b1Rec.Hash()),
		[]byte("2"), ik2.Public().Bytes(), []byte("2"), mustKemPub(t, 9), []byte("2"), mustKemPub(t, 10),
		hb(dev4BadRevRec.Hash()), hb(slot2Rec.Hash()), resetCutoffs)
	if err := st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, u.ID, store.IdentityResetRequest{
		BundleRecord: b2DevBadBytes, DeviceRecords: [][]byte{dev4BadRevBytes}, SlotRecords: [][]byte{slot2Bytes},
	}); !errors.Is(err, store.ErrCutoffStale) {
		t.Fatalf("stale device revoke cutoff in reset batch: got %v, want ErrCutoffStale", err)
	}
	if devsAfterBad, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, "device", u.ID, 0, 10); err != nil || len(devsAfterBad) != 3 {
		t.Fatalf("stale device revoke reset mutated device chain: len=%d err=%v", len(devsAfterBad), err)
	}
	// Good reset commits bundle #2, device #4, slot #2 atomically.
	if err := st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, u.ID, store.IdentityResetRequest{
		BundleRecord: b2Bytes, DeviceRecords: [][]byte{dev4Bytes}, SlotRecords: [][]byte{slot2Bytes},
		RevokedIDs: []string{"dev2"},
		AccountKey: &store.E2EEKeyVersion{ScopeID: u.ID, Version: 2, PublicKey: mustKemPub(t, 9)},
		SlotUpserts: []store.E2EEKeySlot{{
			UserID: u.ID, SlotID: "slot-dev-3", Kind: "device", Wrapped: []byte("w"), PublicKey: mustKemPub(t, 8), AccountWrap: []byte("aw"), AccountKeyVersion: 2,
		}},
	}); err != nil {
		t.Fatalf("CommitIdentityReset: %v", err)
	}
	if rev, err := st.E2EE().IsDeviceRevoked(ctx, store.DefaultOrg, u.ID, "dev2"); err != nil || !rev {
		t.Fatalf("dev2 not marked revoked after reset: %v %v", rev, err)
	}
	// Legacy passphrase slot refused in hosted mode (EE2).
	if err := st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{
		UserID: u.ID, SlotID: "legacy-pp", Kind: "passphrase", Wrapped: []byte("w"),
	}); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("passphrase slot in hosted mode: got %v, want ErrPlaintextRefused", err)
	}

	// rotate_required blocks writes under key version 1 and clears on calendar rotate to version 2.
	if err := st.E2EE().SetCalendarRotateRequired(ctx, store.DefaultOrg, cal.ID, true); err != nil {
		t.Fatal(err)
	}
	kcp2v1 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")})
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "blocked.ics", Component: "VEVENT", UID: "blk-1", Data: v2Skel("blk-1"), Sealed: kcp2v1,
	}, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrRotateRequired) {
		t.Fatalf("write while rotate_required: got %v, want ErrRotateRequired", err)
	}
	// Rotate calendar key to version 2 via AppendChainRecord.
	b2Hash := sum32(b2Bytes)
	seed2 := bytes.Repeat([]byte{0x55}, 64)
	holders2 := bindList(bindFields([]byte("account"), []byte(u.ID), b2Hash, []byte("no")))
	wraps2 := bindList(bindFields([]byte("2"), []byte("account"), []byte(u.ID), sum32(seed2)))
	_, rotChainBytes := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev3"}, dk3,
		[]byte("calendar"), []byte(cal.ID), []byte("2"), []byte("2"), hashList(t, calHead), []byte("rotate"), mustKemPub(t, 11), holders2, wraps2, nil, nil)
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "calendar", ScopeID: cal.ID, Record: rotChainBytes,
		CalendarKey: &store.E2EEKeyVersion{ScopeID: cal.ID, Version: 2, PublicKey: mustKemPub(t, 11)},
	}); err != nil {
		t.Fatalf("rotate calendar chain: %v", err)
	}
	kcp2v2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 2, Provenance: "client", Sealed: []byte("ct2")})
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{
		CalendarID: cal.ID, Name: "after-rot.ics", Component: "VEVENT", UID: "ar-1", Data: v2Skel("ar-1"), Sealed: kcp2v2,
	}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("write after rotation: %v", err)
	}
	_ = pins1Rec
}

// Cross-org and cross-cell isolation + org-admin non-personal calendar scoping (EE13, C5).
func TestE2EECrossOrgCrossCellAndAdminScope(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	st.RequireSealed(true)
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-b", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-offcell", Status: "active", Revision: 1, Enabled: true, HomeRegion: "eu-west-1", Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.ServeCells([]string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*store.User{
		{ID: "u_a", Username: "a", Email: "a@a.test", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-a"},
		{ID: "u_b", Username: "b", Email: "b@b.test", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-b"},
		{ID: "u_off", Username: "off", Email: "off@off.test", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-offcell"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	// Personal calendar in org-a + group calendar in org-a.
	pCal := &store.Calendar{ID: "cal_a_pers", OwnerKind: "user", OwnerID: "u_a", Slug: "pers", Components: []string{"VEVENT"}}
	if err := st.Calendars().CreateCalendar(ctx, pCal, 0); err != nil {
		t.Fatal(err)
	}
	gCal := &store.Calendar{ID: "cal_a_grp", OwnerKind: "group", OwnerID: "cal_a_grp", Slug: "team", Name: "Team", OrgID: "org-a", Components: []string{"VEVENT"}}
	// Group calendar takes org from CreateSealedCalendar when created in org-a.
	ik := mustHybridKey(t)
	g := &store.Group{ID: "grp_a", DisplayName: "Team", OrgID: "org-a"}
	if err := st.Groups().CreateGroup(ctx, g); err != nil {
		t.Fatal(err)
	}
	wrapped := bytes.Repeat([]byte{0x77}, 64)
	gh := sum32([]byte("gh"))
	_, gWrap := mustSignRec(t, contentkey.TypeWrap, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: "u_a", Version: "1"}, ik,
		[]byte("calendar"), []byte(gCal.ID), []byte("1"), []byte("group"), []byte(g.ID), []byte("1"), gh, sum32(wrapped))
	holders := bindList(bindFields([]byte("group"), []byte(g.ID), gh, []byte("no")))
	wraps := bindList(bindFields([]byte("1"), []byte("group"), []byte(g.ID), sum32(wrapped)))
	_, gChain := mustSignRec(t, contentkey.TypeChain, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: "u_a", Version: "1"}, ik,
		[]byte("calendar"), []byte(gCal.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), mustKemPub(t, 21), holders, wraps, nil, nil)
	gCal.Name = ""
	if err := st.E2EE().CreateSealedCalendar(ctx, "org-a", gCal, testMeta(t, gCal.ID), gChain, gWrap, wrapped, 0); err != nil {
		t.Fatalf("CreateSealedCalendar group: %v", err)
	}

	// Non-personal calendars list for org-a returns ONLY cal_a_grp, NEVER cal_a_pers (EE13).
	nonPers, err := st.E2EE().ListOrgNonPersonalCalendars(ctx, "org-a")
	if err != nil || len(nonPers) != 1 || nonPers[0].ID != gCal.ID {
		t.Fatalf("ListOrgNonPersonalCalendars: %+v err=%v", nonPers, err)
	}
	if pers, err := st.E2EE().IsPersonalCalendar(ctx, "org-a", pCal.ID); err != nil || !pers {
		t.Fatalf("IsPersonalCalendar(pCal): %v %v", pers, err)
	}
	if pers, err := st.E2EE().IsPersonalCalendar(ctx, "org-a", gCal.ID); err != nil || pers {
		t.Fatalf("IsPersonalCalendar(gCal): %v %v", pers, err)
	}

	// Cross-org access from org-b to org-a's calendar, group and user is ErrNotFound.
	if _, err := st.E2EE().ListChainRecords(ctx, "org-b", "calendar", gCal.ID, 0, 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-org calendar chain: got %v, want ErrNotFound", err)
	}
	if _, _, _, err := st.E2EE().ChangesSincePaged(ctx, "org-b", pCal.ID, 0, 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-org changes: got %v, want ErrNotFound", err)
	}
	if _, err := st.E2EE().ListAccountWraps(ctx, "org-b", "u_a", false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-org wraps: got %v, want ErrNotFound", err)
	}
	if _, err := st.E2EE().IsPersonalCalendar(ctx, "org-b", pCal.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-org IsPersonalCalendar: got %v, want ErrNotFound", err)
	}

	// Cross-cell org (eu-west-1 when serving us-east-1) is refused on every E2EEStore call.
	if _, err := st.E2EE().ListOrgGroups(ctx, "org-offcell"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("off-cell ListOrgGroups: got %v, want ErrNotFound", err)
	}
	if _, err := st.E2EE().ListAccountKeySlots(ctx, "org-offcell", "u_off"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("off-cell ListAccountKeySlots: got %v, want ErrNotFound", err)
	}
	if err := st.E2EE().MarkDeviceRevoked(ctx, "org-offcell", "u_off", "d1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("off-cell MarkDeviceRevoked: got %v, want ErrNotFound", err)
	}

	// IsDeviceRevoked answers in one query with the same org gate and membership checks.
	if err := st.E2EE().MarkDeviceRevoked(ctx, "org-a", "u_a", "d1"); err != nil {
		t.Fatal(err)
	}
	if rev, err := st.E2EE().IsDeviceRevoked(ctx, "org-a", "u_a", "d1"); err != nil || !rev {
		t.Fatalf("IsDeviceRevoked(d1): %v %v", rev, err)
	}
	if rev, err := st.E2EE().IsDeviceRevoked(ctx, "org-a", "u_a", "d2"); err != nil || rev {
		t.Fatalf("IsDeviceRevoked(d2): %v %v", rev, err)
	}
	for _, c := range []struct {
		org  store.OrgID
		user string
	}{{"org-b", "u_a"}, {"org-offcell", "u_off"}, {"", "u_a"}, {"org-a", "u_missing"}} {
		if _, err := st.E2EE().IsDeviceRevoked(ctx, c.org, c.user, "d1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("IsDeviceRevoked(%q, %q): got %v, want ErrNotFound", c.org, c.user, err)
		}
	}
}

func TestE2EESyncFeedDeletesWrapsAndInbox(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()

	// Update sealed calendar metadata (empty, plaintext and an unknown key version refused, EE3).
	if err := st.E2EE().UpdateSealedCalendarMetadata(ctx, store.DefaultOrg, cal.ID, nil, nil); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("empty sealed metadata: got %v, want ErrPlaintextRefused", err)
	}
	if err := st.E2EE().UpdateSealedCalendarMetadata(ctx, store.DefaultOrg, cal.ID, []byte("new-sealed-meta"), nil); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext sealed metadata: got %v, want ErrPlaintextRefused", err)
	}
	v2, err := contentkey.CalendarKeyFromSeed(cal.ID, 2, bytes.Repeat([]byte{0x31}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if meta, _ := v2.SealCalendarMeta(string(store.DefaultOrg), "n", ""); !errors.Is(st.E2EE().UpdateSealedCalendarMetadata(ctx, store.DefaultOrg, cal.ID, meta, nil), store.ErrInvalidParts) {
		t.Fatal("metadata under a version the calendar lacks was stored")
	}
	newMeta := testMeta(t, cal.ID)
	if err := st.E2EE().UpdateSealedCalendarMetadata(ctx, store.DefaultOrg, cal.ID, newMeta, nil); err != nil {
		t.Fatalf("UpdateSealedCalendarMetadata: %v", err)
	}
	gotCal, err := st.Calendars().GetCalendarByID(ctx, cal.ID)
	if err != nil || !bytes.Equal(gotCal.SealedMetadata, newMeta) {
		t.Fatalf("calendar metadata: %+v err=%v", gotCal, err)
	}

	// Write 3 sealed objects, page changes with limit=2, then conditional delete with parts_version CAS.
	kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")})
	var obj1 *store.CalendarObject
	for i := 1; i <= 3; i++ {
		o := &store.CalendarObject{CalendarID: cal.ID, Name: fmt.Sprintf("o%d.ics", i), Component: "VEVENT", UID: fmt.Sprintf("uid-%d", i), Data: v2Skel(fmt.Sprintf("uid-%d", i)), Sealed: kcp2}
		if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, o, "", true, nil, store.OwnerLimits{}); err != nil {
			t.Fatalf("put o%d: %v", i, err)
		}
		if i == 1 {
			obj1 = o
		}
	}
	// Following the returned sequence delivers every change exactly once: a page that has more
	// continues after its last change, not at the calendar's head.
	var seen []string
	next := int64(0)
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("paging did not finish")
		}
		page, seq, more, err := st.E2EE().ChangesSincePaged(ctx, store.DefaultOrg, cal.ID, next, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range page {
			seen = append(seen, ch.Name)
		}
		if more && seq != page[len(page)-1].Seq {
			t.Fatalf("page %d continues at %d, after its last change %d", pages, seq, page[len(page)-1].Seq)
		}
		next = seq
		if !more {
			break
		}
	}
	if want := []string{"o1.ics", "o2.ics", "o3.ics"}; !slices.Equal(seen, want) {
		t.Fatalf("paged changes %v, want %v", seen, want)
	}
	if err := st.Calendars().PruneChanges(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	first, more, err := st.E2EE().ListSealedObjectNames(ctx, store.DefaultOrg, cal.ID, "", 2)
	if err != nil || !more || len(first) != 2 || first[0] != "o1.ics" || first[1] != "o2.ics" {
		t.Fatalf("first current object page: %v %v %v", first, more, err)
	}
	last, more, err := st.E2EE().ListSealedObjectNames(ctx, store.DefaultOrg, cal.ID, first[1], 2)
	if err != nil || more || len(last) != 1 || last[0] != "o3.ics" {
		t.Fatalf("last current object page: %v %v %v", last, more, err)
	}
	if names, _, err := st.E2EE().ListSealedObjectNames(ctx, "org-other", cal.ID, "", 2); !errors.Is(err, store.ErrNotFound) || len(names) != 0 {
		t.Fatalf("cross-org listing: %v %v", names, err)
	}
	wrongPV := obj1.PartsVersion + 5
	if err := st.E2EE().DeleteSealedObject(ctx, store.DefaultOrg, cal.ID, obj1.Name, obj1.ETag, &wrongPV, nil); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("delete wrong pv: got %v, want ErrPreconditionFailed", err)
	}
	pv := obj1.PartsVersion
	if err := st.E2EE().DeleteSealedObject(ctx, store.DefaultOrg, cal.ID, obj1.Name, obj1.ETag, &pv, nil); err != nil {
		t.Fatalf("DeleteSealedObject: %v", err)
	}

	// Wraps: active wrap returned; former wrap hidden unless includeFormerHandover=true.
	wraps, err := st.E2EE().ListAccountWraps(ctx, store.DefaultOrg, u.ID, false)
	if err != nil || len(wraps.Calendar) != 1 || wraps.Calendar[0].CalendarID != cal.ID {
		t.Fatalf("ListAccountWraps: %+v err=%v", wraps, err)
	}

	// Scheduling inbox: bad skeleton refused; valid item stored, listed, deleted.
	ik := mustHybridKey(t)
	env := contentkey.Envelope{
		Org: string(store.DefaultOrg), SenderAccount: u.ID, SenderBundleHash: sum32([]byte("b")),
		RecipientAccount: u.ID, Method: "REQUEST", UID: "inv-1", Sequence: 1, DTStamp: "20261206T100000Z",
		Provenance: "client", SkeletonHash: contentkey.SkeletonHash(v2Skel("inv-1")), MessageID: "msg-inv-1",
	}
	envRec, err := env.Record(nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = envRec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "d1"}, ik)
	if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, &store.SchedulingInboxItem{
		ID: "inb-bad", UserID: u.ID, Method: "REQUEST", UID: "inv-1", MessageID: "msg-bad",
		Skeleton: v2Skel("inv-1", "SUMMARY:Leak"), EnvelopeRecord: envRec.Encode(), Provenance: "client",
	}); !errors.Is(err, store.ErrInvalidSkeleton) {
		t.Fatalf("bad inbox skeleton: got %v, want ErrInvalidSkeleton", err)
	}
	if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, &store.SchedulingInboxItem{
		ID: "inb-1", UserID: u.ID, Method: "REQUEST", UID: "inv-1", MessageID: "msg-inv-1",
		Skeleton: v2Skel("inv-1"), EnvelopeRecord: envRec.Encode(), Provenance: "client",
	}); err != nil {
		t.Fatalf("PutSchedulingInbox: %v", err)
	}
	inbox, err := st.E2EE().ListSchedulingInbox(ctx, store.DefaultOrg, u.ID, nil, 10)
	if err != nil || len(inbox) != 1 || inbox[0].MessageID != "msg-inv-1" {
		t.Fatalf("ListSchedulingInbox: %+v err=%v", inbox, err)
	}
	if err := st.E2EE().DeleteSchedulingInbox(ctx, store.DefaultOrg, u.ID, "inb-1"); err != nil {
		t.Fatalf("DeleteSchedulingInbox: %v", err)
	}

	// Previous account key & key slots round-trip.
	if err := st.E2EE().PutAccountPreviousKey(ctx, store.DefaultOrg, store.E2EEPreviousKey{
		UserID: u.ID, KeyVersion: 1, SealedSeed: []byte("prev-seed"), Record: []byte("prev-rec"),
	}); err != nil {
		t.Fatal(err)
	}
	pks, err := st.E2EE().ListAccountPreviousKeys(ctx, store.DefaultOrg, u.ID)
	if err != nil || len(pks) != 1 || pks[0].KeyVersion != 1 {
		t.Fatalf("ListAccountPreviousKeys: %+v err=%v", pks, err)
	}
	if err := st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{
		UserID: u.ID, SlotID: "s-dev-1", Kind: "device", Wrapped: []byte("w"), PublicKey: mustKemPub(t, 30), AccountWrap: []byte("aw"), AccountKeyVersion: 1,
	}); err != nil {
		t.Fatal(err)
	}
	slots, err := st.E2EE().ListAccountKeySlots(ctx, store.DefaultOrg, u.ID)
	if err != nil || len(slots) != 1 || slots[0].SlotID != "s-dev-1" {
		t.Fatalf("ListAccountKeySlots: %+v err=%v", slots, err)
	}
}

func TestE2EEAppendChainAndResetScopeBinding(t *testing.T) {
	t.Parallel()
	st, uA, calA := setupE2EEStore(t)
	ctx := context.Background()
	ik := mustHybridKey(t)

	// Create second user B and second calendar B in the same org.
	uB := &store.User{ID: "usr_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, uB); err != nil {
		t.Fatal(err)
	}
	calB := &store.Calendar{ID: "cal_bob_v2", OwnerKind: "user", OwnerID: uB.ID, Slug: "bob", Components: []string{"VEVENT"}}
	wrappedB := bytes.Repeat([]byte{0x42}, 64)
	_, wrapRecB := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: uB.ID, Version: "1"}, ik,
		[]byte("calendar"), []byte(calB.ID), []byte("1"), []byte("account"), []byte(uB.ID), []byte("1"), sum32([]byte("b-bob")), sum32(wrappedB))
	holdersB := bindList(bindFields([]byte("account"), []byte(uB.ID), sum32([]byte("b-bob")), []byte("no")))
	wrapsB := bindList(bindFields([]byte("1"), []byte("account"), []byte(uB.ID), sum32(wrappedB)))
	_, chainRecB := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: uB.ID, Version: "1"}, ik,
		[]byte("calendar"), []byte(calB.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), mustKemPub(t, 40), holdersB, wrapsB, nil, nil)
	if err := st.E2EE().CreateSealedCalendar(ctx, store.DefaultOrg, calB, testMeta(t, calB.ID), chainRecB, wrapRecB, wrappedB, 0); err != nil {
		t.Fatalf("CreateSealedCalendar B: %v", err)
	}

	// Mark BOTH calendars rotate_required = TRUE.
	if err := st.E2EE().SetCalendarRotateRequired(ctx, store.DefaultOrg, calA.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().SetCalendarRotateRequired(ctx, store.DefaultOrg, calB.ID, true); err != nil {
		t.Fatal(err)
	}
	calARecs, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, "calendar", calA.ID, 0, 10)
	if err != nil || len(calARecs) != 1 {
		t.Fatalf("list calA chain: %d %v", len(calARecs), err)
	}
	pubA2 := mustKemPub(t, 41)
	holdersA := bindList(bindFields([]byte("account"), []byte(uA.ID), sum32([]byte("b-alice")), []byte("no")))
	wrapsA := bindList(bindFields([]byte("2"), []byte("account"), []byte(uA.ID), sum32([]byte("w2"))))
	_, rotRecA := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: uA.ID, Version: "dev-1"}, ik,
		[]byte("calendar"), []byte(calA.ID), []byte("2"), []byte("2"), bindList(calARecs[0].Hash), []byte("rotate"), pubA2, holdersA, wrapsA, nil, nil)

	// 1. Cross-calendar CalendarKey on calA rotate targeting calB must be refused, and calB's rotate_required stays TRUE.
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind:   "calendar",
		ScopeID:     calA.ID,
		Record:      rotRecA,
		CalendarKey: &store.E2EEKeyVersion{ScopeID: calB.ID, Version: 2, PublicKey: pubA2},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("cross-calendar CalendarKey: got %v, want ErrChainConflict", err)
	}
	gotCalB, err := st.Calendars().GetCalendarByID(ctx, calB.ID)
	if err != nil || !gotCalB.RotateRequired {
		t.Fatalf("calB rotate_required should remain TRUE: %+v err=%v", gotCalB, err)
	}
	// Mismatched key version or public key on calA itself is also refused.
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind:   "calendar",
		ScopeID:     calA.ID,
		Record:      rotRecA,
		CalendarKey: &store.E2EEKeyVersion{ScopeID: calA.ID, Version: 99, PublicKey: pubA2},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("mismatched CalendarKey version: got %v, want ErrChainConflict", err)
	}
	// Non-account chain trying to upsert another user's slot or account key is refused.
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind: "calendar",
		ScopeID:   calA.ID,
		Record:    rotRecA,
		SlotUpserts: []store.E2EEKeySlot{
			{UserID: uB.ID, SlotID: "evil-slot", Kind: "device", Wrapped: []byte("evil")},
		},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("non-account SlotUpserts: got %v, want ErrChainConflict", err)
	}

	// 2. Seed Bob's legitimate slot and verify Alice's CommitIdentityReset cannot overwrite Bob's slot or account key.
	if err := st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{
		UserID: uB.ID, SlotID: "bob-slot-1", Kind: "recovery", Wrapped: []byte("bob-orig-wrap"), PublicKey: mustKemPub(t, 42),
	}); err != nil {
		t.Fatal(err)
	}
	_, resetBundleA := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: uA.ID, Version: "2"}, ik,
		[]byte(uA.ID), []byte(uA.Email), []byte("1"), emptyV2List(t), []byte("2"), ik.Public().Bytes(),
		[]byte("2"), mustKemPub(t, 43), []byte("2"), mustKemPub(t, 44), nil, nil, emptyV2List(t))
	if err := st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, uA.ID, store.IdentityResetRequest{
		BundleRecord: resetBundleA,
		SlotUpserts: []store.E2EEKeySlot{
			{UserID: uB.ID, SlotID: "bob-slot-1", Kind: "recovery", Wrapped: []byte("hijacked")},
		},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("cross-user CommitIdentityReset SlotUpserts: got %v, want ErrChainConflict", err)
	}
	if err := st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, uA.ID, store.IdentityResetRequest{
		BundleRecord: resetBundleA,
		AccountKey:   &store.E2EEKeyVersion{ScopeID: uB.ID, Version: 9, PublicKey: mustKemPub(t, 45)},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("cross-user CommitIdentityReset AccountKey: got %v, want ErrChainConflict", err)
	}
	bobSlots, err := st.E2EE().ListAccountKeySlots(ctx, store.DefaultOrg, uB.ID)
	if err != nil || len(bobSlots) != 1 || !bytes.Equal(bobSlots[0].Wrapped, []byte("bob-orig-wrap")) {
		t.Fatalf("Bob's key slot was modified: %+v err=%v", bobSlots, err)
	}

	// 3. PinsUpdate on device chain targeting another user is refused.
	_, devRecA := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: uA.ID, Version: "1"}, ik,
		[]byte(uA.ID), []byte("1"), emptyV2List(t), []byte("add"), []byte("dev-a1"), mustKemPub(t, 46), ik.Public().Bytes(), []byte("bridge"), emptyV2List(t), emptyV2List(t))
	_, pinRecB := mustSignRec(t, contentkey.TypePins, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: uB.ID, Version: "1"}, ik,
		[]byte(uB.ID), []byte("1"), emptyV2List(t), sum32([]byte("p")))
	if err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{
		ChainKind:  "device",
		ScopeID:    uA.ID,
		Record:     devRecA,
		PinsUpdate: &store.E2EEPinsUpdate{UserID: uB.ID, Record: pinRecB, Sealed: []byte("p"), AccountKeyVersion: 1},
	}); !errors.Is(err, store.ErrChainConflict) {
		t.Fatalf("cross-user PinsUpdate: got %v, want ErrChainConflict", err)
	}
}

func TestE2EESkeletonOnlyPreservesSealedPartsAndBaseline(t *testing.T) {
	t.Parallel()
	st, _, cal := setupE2EEStore(t)
	ctx := context.Background()

	// Write a sealed v2 recurring object with 1 override.
	skelWithOv := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" +
		"BEGIN:VEVENT\r\nUID:partstat-1\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:alice@example.com\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:partstat-1\r\nRECURRENCE-ID:20261211T090000Z\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261211T100000Z\r\nDTEND:20261211T110000Z\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
	origSealed := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("precious-sealed-content")})
	obj := &store.CalendarObject{CalendarID: cal.ID, Name: "ps.ics", Component: "VEVENT", UID: "partstat-1", Data: skelWithOv, Sealed: origSealed}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, obj, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("initial sealed put: %v", err)
	}
	origPV := obj.PartsVersion

	// Now perform a SkeletonOnly update (e.g., server-side PARTSTAT ACCEPTED answer).
	skelAccepted := bytes.ReplaceAll(skelWithOv, []byte("PARTSTAT=NEEDS-ACTION"), []byte("PARTSTAT=ACCEPTED"))
	upd := &store.CalendarObject{CalendarID: cal.ID, Name: "ps.ics", Component: "VEVENT", UID: "partstat-1", Data: skelAccepted, SkeletonOnly: true}
	if _, err := st.Calendars().PutObjectPlanned(ctx, upd, obj.ETag, false, store.OwnerLimits{}, nil); err != nil {
		t.Fatalf("skeleton-only update over sealed row: %v", err)
	}

	got, err := st.E2EE().GetSealedObject(ctx, store.DefaultOrg, cal.ID, "ps.ics")
	if err != nil {
		t.Fatalf("GetSealedObject after skeleton-only update: %v", err)
	}
	if !bytes.Equal(got.Sealed, origSealed) {
		t.Fatalf("sealed bytes lost/altered after skeleton-only update: got %d bytes, want %d", len(got.Sealed), len(origSealed))
	}
	if got.PartsVersion != origPV {
		t.Fatalf("parts_version changed on skeleton-only update: got %d, want %d", got.PartsVersion, origPV)
	}
	if !bytes.Contains(got.Data, []byte("PARTSTAT=ACCEPTED")) {
		t.Fatalf("updated skeleton not stored")
	}

	// EE16: a SkeletonOnly update that adds overrides over an existing object with a large later
	// patch must still enforce BoundV2 and refuse with ErrObjectTooLarge when it exceeds MaxObjectSize.
	withPatch := mustKCP2(t,
		contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("A"), 20000)},
		contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 2, Label: "edit", Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("P"), 80000)},
	)
	objP := &store.CalendarObject{CalendarID: cal.ID, Name: "ps-bound.ics", Component: "VEVENT", UID: "ps-bound-1", Data: skelWithOv, Sealed: withPatch}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, objP, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("put sealed with patch: %v", err)
	}
	var manyOv bytes.Buffer
	manyOv.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" +
		"BEGIN:VEVENT\r\nUID:ps-bound-1\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nRRULE:FREQ=DAILY;COUNT=25\r\nEND:VEVENT\r\n")
	for i := 1; i <= 20; i++ {
		day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC).AddDate(0, 0, i)
		stamp := day.Format("20060102T150405Z")
		manyOv.WriteString("BEGIN:VEVENT\r\nUID:ps-bound-1\r\nRECURRENCE-ID:" + stamp + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:" + stamp + "\r\nDTEND:" + day.Add(time.Hour).Format("20060102T150405Z") + "\r\nEND:VEVENT\r\n")
	}
	manyOv.WriteString("END:VCALENDAR\r\n")
	updBig := &store.CalendarObject{CalendarID: cal.ID, Name: "ps-bound.ics", Component: "VEVENT", UID: "ps-bound-1", Data: manyOv.Bytes(), SkeletonOnly: true}
	if _, err := st.Calendars().PutObjectPlanned(ctx, updBig, objP.ETag, false, store.OwnerLimits{}, nil); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("skeleton-only update exceeding EE16 bound: got %v, want ErrObjectTooLarge", err)
	}
}

func TestE2EEOutboxEnvelopeRecordCountsAgainstQuotasAndCapsTTL(t *testing.T) {
	t.Parallel()
	st, u, _ := setupE2EEStore(t)
	ctx := context.Background()
	ik := mustHybridKey(t)

	body := v2Skel("out-quota-1")
	env := contentkey.Envelope{
		Org: string(store.DefaultOrg), SenderAccount: u.ID, SenderBundleHash: sum32([]byte("b")),
		RecipientAccount: u.ID, Method: "REQUEST", UID: "out-quota-1", Sequence: 1, DTStamp: "20261206T100000Z",
		Provenance: "client", SkeletonHash: contentkey.SkeletonHash(body), MessageID: "msg-quota-1",
	}
	envRec, err := env.Record(nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = envRec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "d1"}, ik)
	envBytes := envRec.Encode()
	sealed := []byte("sealed-body")

	// Set MaxTotalBytes just above len(body)+len(sealed), below len(body)+len(sealed)+len(envBytes).
	tightCap := int64(len(body) + len(sealed) + 10)
	farFuture := time.Now().UTC().Add(365 * 24 * time.Hour)
	msg := &store.OutboxMessage{
		ID: "out-q1", DedupeKey: "dk-q1", SenderID: u.ID, Recipient: "mailto:bob@example.com",
		Method: "REQUEST", Body: body, Sealed: sealed, EnvelopeRecord: envBytes,
		ExpiresAt: &farFuture, NextAttempt: time.Now().UTC(),
	}
	if err := st.E2EE().SubmitSealedOutbox(ctx, store.DefaultOrg, msg, store.OwnerLimits{MaxTotalBytes: tightCap}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("outbox with envelope_record over MaxTotalBytes: got %v, want ErrQuotaExceeded", err)
	}
	if err := st.E2EE().SubmitSealedOutbox(ctx, store.DefaultOrg, msg, store.OwnerLimits{MaxBytes: tightCap}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("outbox with envelope_record over MaxBytes: got %v, want ErrQuotaExceeded", err)
	}

	// With enough quota, submission succeeds and ExpiresAt is capped to <= now + E2EEOutboxTTL.
	before := time.Now().UTC()
	if err := st.E2EE().SubmitSealedOutbox(ctx, store.DefaultOrg, msg, store.OwnerLimits{}); err != nil {
		t.Fatalf("SubmitSealedOutbox with sufficient quota: %v", err)
	}
	if msg.ExpiresAt == nil || msg.ExpiresAt.After(before.Add(store.E2EEOutboxTTL+time.Minute)) {
		t.Fatalf("ExpiresAt was not capped to 24h TTL: %v", msg.ExpiresAt)
	}
	// DueOutbox must return Sealed, EnvelopeRecord and ExpiresAt for pending rows, and omit rows
	// whose expires_at has passed (EE10).
	due, err := st.Calendars().DueOutbox(ctx, time.Now().UTC().Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("DueOutbox: %v", err)
	}
	if len(due) != 1 {
		t.Fatalf("DueOutbox len = %d, want 1", len(due))
	}
	if !bytes.Equal(due[0].Sealed, sealed) {
		t.Fatalf("DueOutbox Sealed = %q, want %q", due[0].Sealed, sealed)
	}
	if !bytes.Equal(due[0].EnvelopeRecord, envBytes) {
		t.Fatalf("DueOutbox EnvelopeRecord mismatch: got %d bytes, want %d", len(due[0].EnvelopeRecord), len(envBytes))
	}
	if due[0].ExpiresAt == nil || due[0].ExpiresAt.After(before.Add(store.E2EEOutboxTTL+time.Minute)) {
		t.Fatalf("DueOutbox ExpiresAt = %v, want within 24h TTL", due[0].ExpiresAt)
	}
	if expiredDue, err := st.Calendars().DueOutbox(ctx, before.Add(store.E2EEOutboxTTL+time.Hour), 10); err != nil || len(expiredDue) != 0 {
		t.Fatalf("DueOutbox past expires_at: len=%d err=%v, want 0", len(expiredDue), err)
	}
	if err := st.Calendars().FinishOutbox(ctx, msg.ID, "delivered", time.Now().UTC(), ""); err != nil {
		t.Fatalf("FinishOutbox: %v", err)
	}
	if afterFinish, err := st.Calendars().DueOutbox(ctx, time.Now().UTC().Add(time.Minute), 10); err != nil || len(afterFinish) != 0 {
		t.Fatalf("DueOutbox after FinishOutbox: len=%d err=%v, want 0", len(afterFinish), err)
	}
}

// TestE2EEPutSealedObjectSingleTenantEnforcesV2OnSkeletonOnly verifies that PutSealedObject always
// routes through sealV2ForWrite (ValidateV2, BoundV2, and existing KCP2 part preservation) even
// when store.RequireSealed is off (single-tenant E2EE callers).
func TestE2EEPutSealedObjectSingleTenantEnforcesV2OnSkeletonOnly(t *testing.T) {
	t.Parallel()
	st, _, cal := setupE2EEStore(t)
	st.RequireSealed(false) // single-tenant mode: RequireSealed OFF
	ctx := context.Background()

	// 1. SkeletonOnly with forbidden SUMMARY/CN/VALARM is refused with ErrInvalidSkeleton.
	bad := &store.CalendarObject{
		CalendarID: cal.ID, Name: "bad.ics", Component: "VEVENT", UID: "st-bad-1",
		Data: v2Skel("st-bad-1", "SUMMARY:Plaintext Leak"), SkeletonOnly: true,
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, bad, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidSkeleton) {
		t.Fatalf("single-tenant SkeletonOnly with SUMMARY: got %v, want ErrInvalidSkeleton", err)
	}

	// 2. Existing KCP2 sealed row updated with SkeletonOnly preserves KCP2 bytes and enforces EE3.
	kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("sealed-v2-payload")})
	orig := &store.CalendarObject{
		CalendarID: cal.ID, Name: "ev.ics", Component: "VEVENT", UID: "st-ev-1",
		Data: v2Skel("st-ev-1"), Sealed: kcp2,
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, orig, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("seed sealed object: %v", err)
	}
	badUpd := &store.CalendarObject{
		CalendarID: cal.ID, Name: "ev.ics", Component: "VEVENT", UID: "st-ev-1",
		Data: v2Skel("st-ev-1", "SUMMARY:Should Fail"), SkeletonOnly: true,
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, badUpd, orig.ETag, false, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidSkeleton) {
		t.Fatalf("single-tenant SkeletonOnly update with SUMMARY: got %v, want ErrInvalidSkeleton", err)
	}
	okUpd := &store.CalendarObject{
		CalendarID: cal.ID, Name: "ev.ics", Component: "VEVENT", UID: "st-ev-1",
		Data: v2Skel("st-ev-1", "STATUS:CONFIRMED"), SkeletonOnly: true,
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, okUpd, orig.ETag, false, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("single-tenant valid SkeletonOnly update: %v", err)
	}
	got, err := st.E2EE().GetSealedObject(ctx, store.DefaultOrg, cal.ID, "ev.ics")
	if err != nil {
		t.Fatalf("GetSealedObject: %v", err)
	}
	if !bytes.Equal(got.Sealed, kcp2) {
		t.Fatalf("single-tenant SkeletonOnly update dropped/altered KCP2 Sealed: got %d bytes, want %d", len(got.Sealed), len(kcp2))
	}
}

// Single-tenant installs allow plaintext writes on ordinary objects, but a keyless plaintext write
// over an existing KCP2 sealed row must fail closed with ErrPlaintextRefused instead of wiping
// the encrypted parts.
func TestPutObjectRefusesPlaintextOverSealed(t *testing.T) {
	t.Parallel()
	st, _, cal := setupE2EEStore(t)
	ctx := context.Background()
	st.RequireSealed(false)

	kcp2 := mustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("sealed-kcp2-body"),
	})
	orig := &store.CalendarObject{
		CalendarID: cal.ID, Name: "sealed-ev.ics", Component: "VEVENT", UID: "sealed-ev-1",
		Data: v2Skel("sealed-ev-1"), Sealed: kcp2,
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, orig, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("PutSealedObject: %v", err)
	}

	plain := &store.CalendarObject{
		CalendarID: cal.ID, Name: "sealed-ev.ics", Component: "VEVENT", UID: "sealed-ev-1",
		Data: v2Skel("sealed-ev-1", "SUMMARY:Plaintext Clobber"),
	}
	if _, err := st.Calendars().PutObject(ctx, plain, orig.ETag, false, store.OwnerLimits{}); !errors.Is(err, store.ErrPlaintextRefused) {
		t.Fatalf("plaintext PutObject over sealed row: got %v, want ErrPlaintextRefused", err)
	}

	got, err := st.Calendars().GetObject(ctx, cal.ID, "sealed-ev.ics")
	if err != nil {
		t.Fatalf("GetObject after refused plaintext write: %v", err)
	}
	if !bytes.Equal(got.Sealed, kcp2) || got.PartsVersion != orig.PartsVersion || got.ETag != orig.ETag {
		t.Fatalf("sealed row mutated after refused plaintext write: sealed=%q pv=%d etag=%q, want sealed=%q pv=%d etag=%q",
			got.Sealed, got.PartsVersion, got.ETag, kcp2, orig.PartsVersion, orig.ETag)
	}
}

// Deciding a pending resource booking attached to a KCP2 sealed event commits the booking
// decision without modifying the sealed calendar_objects row or logging a phantom sync change.
func TestResourceDecideKeepsSealedObjectAndSkipsBump(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	st.RequireSealed(false)

	approver := &store.User{ID: "u_approver", Username: "approver", Email: "approver@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(ctx, approver); err != nil {
		t.Fatal(err)
	}
	res := &resource.Resource{
		ID:          "0123456789abcdef0123456789abcdef",
		Kind:        resource.Room,
		Name:        "Boardroom",
		Audience:    resource.Everyone,
		Approval:    resource.Approvers,
		Approvers:   []string{approver.ID},
		MaxMinutes:  resource.DefaultMinutes,
		HorizonDays: resource.DefaultHorizonDays,
		Enabled:     true,
	}
	if err := st.Resources().CreateResource(ctx, res); err != nil {
		t.Fatalf("CreateResource: %v", err)
	}

	kcp2 := mustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("sealed-room-event"),
	})
	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Hour)
	dtStart := now.Format("20060102T150405Z")
	dtEnd := now.Add(time.Hour).Format("20060102T150405Z")
	skel := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:sealed-room-1\r\nDTSTAMP:20261206T090000Z\r\n" +
		"DTSTART:" + dtStart + "\r\nDTEND:" + dtEnd + "\r\n" +
		"ORGANIZER:mailto:" + u.Email + "\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:" + string(resource.Address(res.ID)) + "\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n")
	startUnix, endUnix := now.Unix(), now.Add(time.Hour).Unix()
	obj := &store.CalendarObject{
		CalendarID: cal.ID, Name: "sealed-room.ics", Component: "VEVENT", UID: "sealed-room-1",
		Data: skel, Sealed: kcp2, WriterID: u.ID, FirstStart: startUnix, LastEnd: &endUnix,
	}
	if _, err := st.Calendars().PutObject(ctx, obj, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("PutObject sealed room event: %v", err)
	}
	calBefore, err := st.Calendars().GetCalendarByID(ctx, cal.ID)
	if err != nil {
		t.Fatalf("GetCalendarByID before Decide: %v", err)
	}
	reqs, err := st.Resources().Requests(ctx, approver.ID)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("pending resource requests: got %d err=%v, want 1", len(reqs), err)
	}

	if err := st.Resources().Decide(ctx, reqs[0].ID, approver.ID, true); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	bookings, err := st.Resources().BookingsIn(ctx, cal.ID)
	if err != nil || bookings["sealed-room.ics"][res.ID] == nil || bookings["sealed-room.ics"][res.ID].Status != resource.Accepted {
		t.Fatalf("booking status after Decide: got %+v err=%v, want accepted", bookings, err)
	}
	calAfter, err := st.Calendars().GetCalendarByID(ctx, cal.ID)
	if err != nil {
		t.Fatalf("GetCalendarByID after Decide: %v", err)
	}
	if calAfter.Seq != calBefore.Seq {
		t.Fatalf("Decide emitted phantom sync bump on sealed row: seq %d -> %d", calBefore.Seq, calAfter.Seq)
	}
	got, err := st.Calendars().GetObject(ctx, cal.ID, "sealed-room.ics")
	if err != nil {
		t.Fatalf("GetObject after Decide: %v", err)
	}
	if !bytes.Equal(got.Sealed, kcp2) || !bytes.Equal(got.Data, skel) || got.ETag != obj.ETag {
		t.Fatalf("sealed object mutated by Decide: sealed=%q etag=%q, want sealed=%q etag=%q", got.Sealed, got.ETag, kcp2, obj.ETag)
	}
}

func TestHostedPreviousKeyHistoryIsImmutable(t *testing.T) {
	t.Parallel()
	st, user, _ := setupE2EEStore(t)
	ctx := context.Background()
	if err := st.Settings().SetSetting(ctx, store.TenancySetting, "multi"); err != nil {
		t.Fatal(err)
	}
	first := store.E2EEPreviousKey{UserID: user.ID, KeyVersion: 1, SealedSeed: []byte("sealed"), Record: []byte("signed")}
	put := func(pk store.E2EEPreviousKey) error {
		return st.E2EE().PutAccountPreviousKey(ctx, store.DefaultOrg, pk)
	}
	for range 2 {
		if err := put(first); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"sealed seed", "record"} {
		changed := first
		if field == "record" {
			changed.Record = []byte("different record")
		} else {
			changed.SealedSeed = []byte("different seed")
		}
		if err := put(changed); !errors.Is(err, store.ErrChainConflict) {
			t.Fatalf("conflicting %s: got %v, want ErrChainConflict", field, err)
		}
	}
	got, err := st.E2EE().ListAccountPreviousKeys(ctx, store.DefaultOrg, user.ID)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0].SealedSeed, first.SealedSeed) || !bytes.Equal(got[0].Record, first.Record) {
		t.Fatalf("original previous key was not retained: %v", err)
	}
}

func TestKeySlotKindsFollowTenancy(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"single", "multi"} {
		t.Run(mode, func(t *testing.T) {
			st, user, _ := setupE2EEStore(t)
			ctx := context.Background()
			if err := st.Settings().SetSetting(ctx, store.TenancySetting, mode); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"device", "passkey", "recovery", "keyring", "unrecognized"} {
				slot := store.E2EEKeySlot{UserID: user.ID, SlotID: kind, Kind: kind, Wrapped: []byte("wrapped")}
				want := kind == "device" || mode == "multi" && kind == "keyring" ||
					mode == "single" && (kind == "passkey" || kind == "recovery")
				for _, write := range []func(context.Context, store.OrgID, store.E2EEKeySlot) error{
					st.E2EE().CreateAccountKeySlot, st.E2EE().UpsertAccountKeySlot,
				} {
					err := write(ctx, store.DefaultOrg, slot)
					if (err == nil) != want {
						t.Errorf("%s slot on %s: %v, want success %t", kind, mode, err, want)
					}
				}
			}
		})
	}
}

// Key material counts for no storage quota, so a hosted server bounds it. Past the ordinary limit
// nothing gives anybody access any more, while a device can still be revoked, up to the hard one.
func TestHostedKeyLimits(t *testing.T) {
	t.Parallel()
	const roomy = 1 << 30
	ctx := context.Background()
	type world struct {
		st     store.Store
		device func(action, id string) error
		// deviceHead is what the next device record names as the one before it.
		deviceHead func() []byte
		slot       func(id string, size int) error
		prev       func(version uint64) error
		rotate     func(actor string) error // the calendar's key
		// wrap gives a group the calendar's newest key, a new one when reason is "rotate", sealed to the
		// group's key of version groupKey. It is alice's.
		wrap  func(reason, group string, groupKey int) error
		grant func(actor, action, role string) error
		reset func() error
		// resetWith is a reset with slots, a previous key and device records. revoke takes a device away and
		// brings them along.
		resetWith func(slots []string, version uint64, devices ...[]byte) error
		revoke    func(id string, slots []string, version uint64, pins int) error
		group     func(actor string) error // shares the calendar with a new group
		unslot    func(id string) error    // removes a slot
		// member adds bob to a group or removes him, rekey gives the group its next key.
		member func(actor, group, action string) error
		rekey  func(actor, group string) error
	}
	setup := func(t *testing.T) world {
		st, u, cal := setupE2EEStore(t)
		as := func(actor string) contentkey.SignerRef {
			return contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: actor, Version: "d"}
		}
		if err := st.Users().CreateUser(ctx, &store.User{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}); err != nil {
			t.Fatal(err)
		}
		if err := st.Settings().SetSetting(ctx, store.TenancySetting, "multi"); err != nil {
			t.Fatal(err)
		}
		// next is a chain's next number and the hash before it.
		next := func(kind, id string) (seq []byte, parents []byte, head [32]byte) {
			t.Helper()
			recs, err := st.E2EE().ListChainRecords(ctx, store.DefaultOrg, kind, id, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if len(recs) == 0 {
				return []byte("1"), emptyV2List(t), head
			}
			head = [32]byte(recs[len(recs)-1].Hash)
			return []byte(strconv.Itoa(len(recs) + 1)), hashList(t, head), head
		}
		cutoffs := func() []byte {
			_, _, head := next("calendar", cal.ID)
			return cutoffList(t, contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", cal.ID), Head: head, Current: true})
		}
		key, seq, parents := mustHybridKey(t), 0, emptyV2List(t)
		slotRows := func(ids []string) (out []store.E2EEKeySlot) {
			for _, id := range ids {
				out = append(out, store.E2EEKeySlot{UserID: u.ID, SlotID: id, Kind: "device", Wrapped: []byte{1}})
			}
			return out
		}
		previous := func(version uint64) *store.E2EEPreviousKey {
			if version == 0 {
				return nil
			}
			return &store.E2EEPreviousKey{UserID: u.ID, KeyVersion: version, SealedSeed: []byte("sealed"), Record: []byte("signed")}
		}
		resetWith := func(slots []string, version uint64, devices ...[]byte) error {
			t.Helper()
			seq, prev, _ := next("bundle", u.ID)
			_, raw := mustSignRec(t, contentkey.TypeBundle, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: string(seq)}, key,
				[]byte(u.ID), []byte(u.Email), seq, prev, seq, key.Public().Bytes(), seq, mustKemPub(t, 4), seq, mustKemPub(t, 5), nil, nil, emptyV2List(t))
			return st.E2EE().CommitIdentityReset(ctx, store.DefaultOrg, u.ID, store.IdentityResetRequest{BundleRecord: raw, DeviceRecords: devices,
				SlotUpserts: slotRows(slots), PreviousKey: previous(version)})
		}
		return world{st: st, resetWith: resetWith, deviceHead: func() []byte { return parents },
			revoke: func(id string, slots []string, version uint64, pins int) error {
				t.Helper()
				rec, raw := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, key,
					[]byte(u.ID), []byte(strconv.Itoa(seq+1)), parents, []byte("revoke"), []byte(id), nil, nil, nil, cutoffs(), emptyV2List(t))
				req := store.AppendChainRequest{ChainKind: "device", ScopeID: u.ID, Record: raw, SlotUpserts: slotRows(slots), PreviousKey: previous(version)}
				if pins > 0 {
					n, prev, _ := next("pins", u.ID)
					_, praw := mustSignRec(t, contentkey.TypePins, string(store.DefaultOrg), as(u.ID), key, []byte(u.ID), n, prev, sum32([]byte("x")))
					req.PinsUpdate = &store.E2EEPinsUpdate{UserID: u.ID, Record: praw, Sealed: make([]byte, pins), AccountKeyVersion: 1}
				}
				err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, req)
				if err == nil {
					seq, parents = seq+1, hashList(t, rec.Hash())
				}
				return err
			},
			device: func(action, id string) error {
				t.Helper()
				var kem, sign, kind []byte
				cut := cutoffs()
				if action == "add" {
					kem, sign, kind, cut = mustKemPub(t, 2), key.Public().Bytes(), []byte("bridge"), emptyV2List(t)
				}
				rec, raw := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, key,
					[]byte(u.ID), []byte(strconv.Itoa(seq+1)), parents, []byte(action), []byte(id), kem, sign, kind, cut, emptyV2List(t))
				err := st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "device", ScopeID: u.ID, Record: raw})
				if err == nil {
					seq, parents = seq+1, hashList(t, rec.Hash())
				}
				return err
			},
			slot: func(id string, size int) error {
				s := store.E2EEKeySlot{UserID: u.ID, SlotID: id, Kind: "device", Wrapped: bytes.Repeat([]byte{1}, size)}
				err := st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, s)
				s.SlotID += "-new"
				if cerr := st.E2EE().CreateAccountKeySlot(ctx, store.DefaultOrg, s); err != nil && !errors.Is(cerr, store.ErrQuotaExceeded) && !errors.Is(cerr, store.ErrObjectTooLarge) {
					t.Errorf("creating a slot: %v, writing one: %v", cerr, err)
				}
				return err
			},
			prev: func(version uint64) error {
				return st.E2EE().PutAccountPreviousKey(ctx, store.DefaultOrg, store.E2EEPreviousKey{UserID: u.ID, KeyVersion: version, SealedSeed: []byte("sealed"), Record: []byte("signed")})
			},
			rotate: func(actor string) error {
				t.Helper()
				seq, prev, _ := next("calendar", cal.ID)
				version, _ := strconv.ParseUint(string(seq), 10, 64)
				pub, hash := mustKemPub(t, 3), sum32([]byte("x"))
				_, raw := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: actor, Version: "d"}, key,
					[]byte("calendar"), []byte(cal.ID), seq, seq, prev, []byte("rotate"), pub, bindList(bindFields([]byte("account"), []byte(actor), hash, []byte("no"))),
					bindList(bindFields(seq, []byte("account"), []byte(actor), hash)), nil, nil)
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "calendar", ScopeID: cal.ID, Record: raw, ActorUserID: actor,
					CalendarKey: &store.E2EEKeyVersion{ScopeID: cal.ID, Version: version, PublicKey: pub}})
			},
			wrap: func(reason, group string, groupKey int) error {
				t.Helper()
				seq, prev, _ := next("calendar", cal.ID)
				db, q := store.DBForTest(st)
				var version uint64
				var pub []byte
				if err := db.QueryRowContext(ctx, q(`SELECT version, public_key FROM calendar_keys WHERE calendar_id = ? ORDER BY version DESC LIMIT 1`), cal.ID).Scan(&version, &pub); err != nil {
					t.Fatal(err)
				}
				req := store.AppendChainRequest{ChainKind: "calendar", ScopeID: cal.ID, ActorUserID: u.ID}
				if reason == "rotate" {
					version, pub = version+1, mustKemPub(t, 3)
					req.CalendarKey = &store.E2EEKeyVersion{ScopeID: cal.ID, Version: version, PublicKey: pub}
				}
				ver, seed, hash := []byte(strconv.FormatUint(version, 10)), bytes.Repeat([]byte{0x33}, 64), sum32([]byte("x"))
				_, wrap := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg), as(u.ID), key,
					[]byte("calendar"), []byte(cal.ID), ver, []byte("group"), []byte(group), []byte(strconv.Itoa(groupKey)), hash, sum32(seed))
				_, req.Record = mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg), as(u.ID), key,
					[]byte("calendar"), []byte(cal.ID), seq, ver, prev, []byte(reason), pub, bindList(bindFields([]byte("group"), []byte(group), hash, []byte("no"))),
					bindList(bindFields(ver, []byte("group"), []byte(group), sum32(seed))), nil, nil)
				req.CalendarGroupWraps = []store.E2EECalendarGroupWrap{{CalendarID: cal.ID, Version: version, GroupID: group, WrappedSeed: seed, WrapperID: u.ID, WrapperDevice: "d", WrapRecord: wrap}}
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, req)
			},
			grant: func(actor, action, role string) error {
				t.Helper()
				seq, prev, _ := next("grant", cal.ID)
				var as, cut []byte = nil, cutoffs()
				if action == "grant" {
					as = []byte(role)
					if role == "editor" {
						cut = emptyV2List(t)
					}
				}
				_, raw := mustSignRec(t, contentkey.TypeGrant, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: actor, Version: "d"}, key,
					[]byte(cal.ID), seq, prev, []byte(action), []byte("account"), []byte("u_bob"), as, nil, cut, emptyV2List(t))
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "grant", ScopeID: cal.ID, Record: raw, ActorUserID: actor})
			},
			group: func(actor string) error {
				t.Helper()
				g := &store.Group{ID: "grp_" + actor, DisplayName: actor, Source: store.GroupSourceLocal, OrgID: store.DefaultOrg}
				if err := st.Groups().CreateGroup(ctx, g); err != nil {
					t.Fatal(err)
				}
				signer, bundle := contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: actor, Version: "d"}, sum32([]byte("x"))
				first, roster := mustSignRec(t, contentkey.TypeRoster, string(store.DefaultOrg), signer, key,
					[]byte(g.ID), []byte("1"), emptyV2List(t), []byte("add"), []byte("u_bob"), bundle, []byte("yes"), emptyV2List(t), emptyV2List(t))
				hash := first.Hash()
				seq, prev, _ := next("grant", cal.ID)
				_, raw := mustSignRec(t, contentkey.TypeGrant, string(store.DefaultOrg), signer, key,
					[]byte(cal.ID), seq, prev, []byte("grant"), []byte("group"), []byte(g.ID), []byte("editor"), hash[:], emptyV2List(t), emptyV2List(t))
				return st.E2EE().BootstrapGroupGrant(ctx, store.DefaultOrg, cal.ID, g.ID, roster, raw, actor, false, nil)
			},
			unslot: func(id string) error {
				t.Helper()
				seq, prev, _ := next("slot", u.ID)
				_, raw := mustSignRec(t, contentkey.TypeSlot, string(store.DefaultOrg), as(u.ID), key,
					[]byte(u.ID), []byte(id), nil, nil, seq, prev, []byte("remove"), emptyV2List(t))
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "slot", ScopeID: u.ID, Record: raw, ActorUserID: u.ID})
			},
			member: func(actor, group, action string) error {
				t.Helper()
				seq, prev, _ := next("roster", group)
				bundle, compared := sum32([]byte("x")), []byte("yes")
				if action == "remove" {
					bundle, compared = nil, nil
				}
				_, raw := mustSignRec(t, contentkey.TypeRoster, string(store.DefaultOrg), as(actor), key,
					[]byte(group), seq, prev, []byte(action), []byte("u_bob"), bundle, compared, cutoffs(), emptyV2List(t))
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "roster", ScopeID: group, Record: raw, ActorUserID: actor})
			},
			rekey: func(actor, group string) error {
				t.Helper()
				seq, prev, _ := next("group", group)
				version, _ := strconv.ParseUint(string(seq), 10, 64)
				pub, hash := mustKemPub(t, 3), sum32([]byte("x"))
				_, raw := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg), as(actor), key,
					[]byte("group"), []byte(group), seq, seq, prev, []byte("rotate"), pub, bindList(bindFields([]byte("account"), []byte(actor), hash, []byte("no"))),
					bindList(bindFields(seq, []byte("account"), []byte(actor), hash)), nil, nil)
				return st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, store.AppendChainRequest{ChainKind: "group", ScopeID: group, Record: raw, ActorUserID: actor,
					GroupKey: &store.E2EEKeyVersion{ScopeID: group, Version: version, PublicKey: pub}, MarkGroupRotate: true})
			},
			reset: func() error {
				t.Helper()
				seq, _, _ := next("bundle", u.ID)
				return resetWith([]string{"new-" + string(seq)}, 0)
			}}
	}
	ok := func(t *testing.T, what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	full := func(t *testing.T, what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrQuotaExceeded) {
			t.Fatalf("%s: %v, want ErrQuotaExceeded", what, err)
		}
	}
	t.Run("records", func(t *testing.T) {
		w := setup(t)
		store.SetKeyLimitsForTest(w.st, 2, 4, roomy, roomy, 9, 9)
		ok(t, "1", w.device("add", "d1"))
		ok(t, "2", w.device("add", "d2"))
		full(t, "a third device", w.device("add", "d3"))
		ok(t, "revoke d1", w.device("revoke", "d1"))
		ok(t, "revoke d2", w.device("revoke", "d2"))
		full(t, "past the hard limit", w.device("revoke", "d2"))
		w.st.RequireSealed(false)
		ok(t, "not hosted", w.device("add", "d3"))
	})
	t.Run("bytes", func(t *testing.T) {
		w := setup(t)
		ok(t, "1", w.device("add", "d1"))
		store.SetKeyLimitsForTest(w.st, 99, 99, 100, 1<<20, 9, 9)
		full(t, "a second device", w.device("add", "d2"))
		full(t, "a slot", w.slot("s1", 10))
		ok(t, "revoke d1", w.device("revoke", "d1"))
		ok(t, "a previous key, which a new key needs", w.prev(1))
		store.SetKeyLimitsForTest(w.st, 99, 99, 100, 100, 9, 9)
		full(t, "past the hard limit, a previous key", w.prev(2))
		ok(t, "past the hard limit, a revoke", w.device("revoke", "d1"))
	})
	// Somebody a calendar is shared with can write to its chains, and all of that counts for its owner. It
	// must not use up what the owner needs to share, let alone to take the access away again.
	t.Run("an editor leaves the owner room", func(t *testing.T) {
		w := setup(t)
		ok(t, "share", w.grant("u_alice", "grant", "editor"))
		store.SetKeyLimitsForTest(w.st, 6, 8, roomy, roomy, 9, 9) // records: half of 6
		ok(t, "bob's 2nd", w.rotate("u_bob"))
		ok(t, "bob's 3rd", w.rotate("u_bob"))
		full(t, "bob's 4th", w.rotate("u_bob"))
		ok(t, "the owner's 4th", w.rotate("u_alice"))
		ok(t, "bob's 2nd grant", w.grant("u_bob", "grant", "reader"))
		ok(t, "bob's 3rd grant", w.grant("u_bob", "revoke", ""))
		full(t, "bob's 4th grant, a share", w.grant("u_bob", "grant", "editor"))
		full(t, "bob's 4th grant, a lowered role", w.grant("u_bob", "grant", "reader"))
		full(t, "bob's 4th grant, a revoke", w.grant("u_bob", "revoke", ""))
		full(t, "bob's 4th grant, with a new group", w.group("u_bob"))
		ok(t, "the owner's share", w.grant("u_alice", "grant", "editor"))
		ok(t, "the owner's revoke", w.grant("u_alice", "revoke", ""))
		ok(t, "the owner's next key", w.rotate("u_alice"))
		ok(t, "the owner's share with a new group", w.group("u_alice"))
		store.SetKeyLimitsForTest(w.st, 99, 99, 120_000, 120_000, 9, 9) // bytes: half of 120,000
		n := 0
		for ; w.rotate("u_bob") == nil; n++ {
		}
		if n == 0 || n > 10 {
			t.Fatalf("bob wrote %d records of about 4 KB", n)
		}
		for n = 0; w.grant("u_bob", "revoke", "") == nil; n++ {
		}
		if n > 5 {
			t.Fatalf("bob wrote %d more grants", n)
		}
		ok(t, "the owner's next device", w.device("add", "d1"))
		ok(t, "the owner's next key", w.rotate("u_alice"))
		store.SetKeyLimitsForTest(w.st, 99, 99, 100, 100, 1, 1) // everything is over the hard limit
		full(t, "the owner's next key", w.rotate("u_alice"))
		full(t, "a share", w.grant("u_alice", "grant", "editor"))
		ok(t, "a lowered role", w.grant("u_alice", "grant", "reader"))
		ok(t, "a revoke", w.grant("u_alice", "revoke", ""))
		ok(t, "a device revoke", w.device("revoke", "d1"))
		ok(t, "a new identity", w.reset())
		ok(t, "and another, with its slot", w.reset())
	})
	// What takes access away has room of its own, but not without end: it counts for no storage quota.
	t.Run("removals have their own room", func(t *testing.T) {
		w := setup(t)
		ok(t, "share", w.grant("u_alice", "grant", "editor"))
		ok(t, "a device", w.device("add", "d1"))
		const hard, reserve = 100, 100_000
		store.SetKeyLimitsForTest(w.st, 99, 99, hard, hard, 9, 9) // everything is over the hard limit
		store.SetKeyReserveForTest(w.st, reserve)
		ok(t, "a device revoke", w.device("revoke", "d1"))
		ok(t, "a revoke", w.grant("u_alice", "revoke", ""))
		ok(t, "a new identity", w.reset())
		if err := w.unslot(strings.Repeat("s", 8<<10)); !errors.Is(err, store.ErrObjectTooLarge) {
			t.Fatalf("a slot removal of more than 8 KiB: %v, want ErrObjectTooLarge", err)
		}
		n := 0
		var err error
		for ; err == nil; n++ {
			err = w.unslot("s1")
		}
		full(t, "past the reserve", err)
		full(t, "a new identity past the reserve", w.reset())
		db, q := store.DBForTest(w.st)
		var kept int64
		if err := db.QueryRowContext(ctx, q(`SELECT SUM(LENGTH(record)) FROM account_chain_records WHERE user_id = ?`), "u_alice").Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if n < 5 || kept > hard+reserve {
			t.Fatalf("%d removals, %d bytes kept", n, kept)
		}
	})
	// A group belongs to nobody. One member's records must not keep the others from changing its key once
	// that member is gone.
	t.Run("a member leaves the group room", func(t *testing.T) {
		w := setup(t)
		for _, id := range []string{"grp", "grp2"} {
			if err := w.st.Groups().CreateGroup(ctx, &store.Group{ID: id, DisplayName: id, Source: store.GroupSourceLocal, OrgID: store.DefaultOrg}); err != nil {
				t.Fatal(err)
			}
		}
		store.SetKeyLimitsForTest(w.st, 4, 8, roomy, roomy, 9, 9) // key changes: 6, one person 3, removals 8
		ok(t, "alice adds bob", w.member("u_alice", "grp", "add"))
		for range 3 {
			ok(t, "bob's key", w.rekey("u_bob", "grp"))
		}
		full(t, "bob's 4th key", w.rekey("u_bob", "grp"))
		for range 3 {
			ok(t, "alice's key", w.rekey("u_alice", "grp"))
		}
		full(t, "a 7th key", w.rekey("u_carol", "grp"))
		db, q := store.DBForTest(w.st)
		if _, err := db.ExecContext(ctx, q(`INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('grp', 6, 'u_bob', ?, 'u_alice', 'd', ?)`), []byte("seed"), []byte("record")); err != nil {
			t.Fatal(err)
		}
		full(t, "a 7th key while bob is a member", w.rekey("u_carol", "grp"))
		ok(t, "alice removes bob", w.member("u_alice", "grp", "remove"))
		ok(t, "the key after bob", w.rekey("u_alice", "grp"))
		full(t, "another key", w.rekey("u_carol", "grp"))

		// The same for its members' list.
		for _, action := range []string{"add", "remove", "remove", "remove"} {
			ok(t, "bob's change", w.member("u_bob", "grp2", action))
		}
		full(t, "bob's next share", w.member("u_bob", "grp2", "add"))
		full(t, "bob's 5th removal", w.member("u_bob", "grp2", "remove"))
		ok(t, "alice's removal", w.member("u_alice", "grp2", "remove"))

		// And in bytes: one person half of what adding somebody allows, so that anybody can still be added, and
		// half of the hard limit for removals.
		store.SetKeyLimitsForTest(w.st, 99, 99, 160_000, 240_000, 9, 9)
		written := func() (n int64) {
			for _, chain := range []string{"group", "roster"} {
				recs, err := w.st.E2EE().ListChainRecords(ctx, store.DefaultOrg, chain, "grp2", 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range recs {
					if rec, err := contentkey.DecodeRecord(r.Record); err == nil && rec.Sigs[0].Signer.ID == "u_bob" {
						n += int64(len(r.Record))
					}
				}
			}
			return n
		}
		for w.rekey("u_bob", "grp2") == nil {
		}
		if n := written(); n > 80_000 || n < 70_000 {
			t.Fatalf("bob wrote %d bytes, want just under 80,000", n)
		}
		full(t, "bob's next share", w.member("u_bob", "grp2", "add"))
		ok(t, "alice adds somebody", w.member("u_alice", "grp2", "add"))
		ok(t, "alice's key", w.rekey("u_alice", "grp2"))
		for w.member("u_bob", "grp2", "remove") == nil {
		}
		if n := written(); n > 120_000 || n < 110_000 {
			t.Fatalf("bob wrote %d bytes with removals, want just under 120,000", n)
		}
		ok(t, "alice adds somebody again", w.member("u_alice", "grp2", "add"))
	})
	t.Run("a calendar's key after a removal", func(t *testing.T) {
		w := setup(t)
		store.SetKeyLimitsForTest(w.st, 2, 6, roomy, roomy, 9, 9)
		ok(t, "share", w.grant("u_alice", "grant", "editor"))
		for w.rotate("u_alice") == nil {
		}
		db, q := store.DBForTest(w.st)
		if _, err := db.ExecContext(ctx, q(`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed) SELECT calendar_id, MAX(version), 'u_bob', ? FROM calendar_keys WHERE calendar_id = 'cal_alice' GROUP BY calendar_id`), []byte("seed")); err != nil {
			t.Fatal(err)
		}
		full(t, "another key", w.rotate("u_alice"))
		ok(t, "revoke", w.grant("u_alice", "revoke", ""))
		ok(t, "the key after bob", w.rotate("u_alice"))
		full(t, "another key", w.rotate("u_alice"))
	})
	exec := func(t *testing.T, w world, query string, args ...any) {
		t.Helper()
		db, q := store.DBForTest(w.st)
		if _, err := db.ExecContext(ctx, q(query), args...); err != nil {
			t.Fatal(err)
		}
	}
	// noKeyLeft lets the calendar's chain grow only by the next key after a removal.
	noKeyLeft := func(t *testing.T, w world) {
		t.Helper()
		n, err := store.RowCountForTest(w.st, "calendar_chain_records", "calendar_id = 'cal_alice' AND chain = 'calendar'")
		if err != nil {
			t.Fatal(err)
		}
		store.SetKeyLimitsForTest(w.st, int64(n)-1, int64(n)+1, roomy, roomy, 9, 9)
	}
	// shared is a calendar whose newest key the group has. bob is a member, and has the group's key if holds.
	const grp = "grp_u_alice"
	shared := func(t *testing.T, holds bool) world {
		t.Helper()
		w := setup(t)
		for range 4 { // so that noKeyLeft leaves room in the chains of the group
			ok(t, "a key", w.rotate("u_alice"))
		}
		ok(t, "share with a group", w.group("u_alice"))
		ok(t, "the group's first key", w.rekey("u_alice", grp))
		if holds {
			exec(t, w, `INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES (?, 1, 'u_bob', ?, 'u_alice', 'd', ?)`, grp, []byte("seed"), []byte("record"))
		}
		ok(t, "the group's calendar key", w.wrap("rotate", grp, 1))
		return w
	}
	// from makes bob and the group the directory's that how names.
	from := func(t *testing.T, w world, how string) {
		t.Helper()
		switch how {
		case "SCIM":
			exec(t, w, `UPDATE users SET sso_provider = 'scim', sso_subject = 'sub-bob', sso_issuer = ? WHERE id = 'u_bob'`, suiteBinding)
			exec(t, w, `UPDATE groups SET source = 'scim' WHERE id = ?`, grp)
		case "KyIdentity":
			exec(t, w, `UPDATE groups SET source = 'suite', external_id = 's1' WHERE id = ?`, grp)
		}
	}
	// A member who leaves a group may have opened its calendars' newest keys, on whichever way they left.
	leave := map[string]func(t *testing.T, w world) error{
		"the members' list": func(t *testing.T, w world) error { return w.member("u_alice", grp, "remove") },
		"an administrator":  func(t *testing.T, w world) error { return w.st.Groups().RemoveGroupMember(ctx, grp, "u_bob") },
		"SCIM": func(t *testing.T, w world) error {
			_, err := w.st.Groups().UpdateSCIMGroup(ctx, suiteScope, grp, func(g *store.Group) error {
				if !slices.Equal(g.Members, []string{"u_bob"}) {
					t.Errorf("members %v", g.Members)
				}
				g.Members = nil
				return nil
			})
			return err
		},
		"KyIdentity": func(t *testing.T, w world) error {
			ch, err := w.st.Org(store.DefaultOrg).ReconcileSuiteGroup(ctx, suiteScope, store.SuiteGroup{ID: "s1"})
			if err == nil && ch.Removed != 1 {
				t.Errorf("%d removed", ch.Removed)
			}
			return err
		},
	}
	for how, out := range leave {
		t.Run("a calendar's key after a member left its group: "+how, func(t *testing.T) {
			w := shared(t, true)
			from(t, w, how)
			noKeyLeft(t, w)
			full(t, "another key", w.rotate("u_alice"))
			ok(t, "bob leaves", out(t, w))
			for _, due := range []struct{ table, id string }{{"groups", grp}, {"calendars", "cal_alice"}} {
				if n, err := store.RowCountForTest(w.st, due.table, "rotate_required = TRUE AND id = '"+due.id+"'"); err != nil || n != 1 {
					t.Errorf("%s: %d due for a new key, %v", due.table, n, err)
				}
			}
			ok(t, "the key after bob", w.rotate("u_alice"))
			noKeyLeft(t, w)
			full(t, "another key", w.rotate("u_alice"))
		})
		t.Run("no key was with who left: "+how, func(t *testing.T) {
			w := shared(t, false)
			from(t, w, how)
			ok(t, "bob leaves", out(t, w))
			noKeyLeft(t, w)
			full(t, "another key", w.rotate("u_alice"))
		})
	}
	t.Run("a removal counts once", func(t *testing.T) {
		w := shared(t, true)
		ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
		ok(t, "the group's next key", w.rekey("u_alice", grp))
		ok(t, "the calendar's, for the group", w.wrap("rotate", grp, 2))
		ok(t, "bob is removed again", w.member("u_alice", grp, "remove"))
		noKeyLeft(t, w)
		full(t, "another key", w.rotate("u_alice"))
	})
	t.Run("the same key shared again after a removal", func(t *testing.T) {
		w := shared(t, true)
		exec(t, w, `INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed) VALUES ('cal_alice', 6, 'u_alice', ?)`, []byte("seed"))
		ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
		ok(t, "the group's next key", w.rekey("u_alice", grp))
		ok(t, "the calendar's key again", w.wrap("share", grp, 2))
		noKeyLeft(t, w)
		ok(t, "the key after bob", w.rotate("u_alice"))
	})
	t.Run("a new key sealed to a group key that who left has", func(t *testing.T) {
		w := shared(t, true)
		ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
		ok(t, "a new key, with the group's old one", w.wrap("rotate", grp, 1))
		noKeyLeft(t, w)
		ok(t, "the key after that", w.rotate("u_alice"))
	})
	// Who only has another version of the group's key could not open what is sealed to this one.
	for how, versions := range map[string][2]int{"an older": {1, 2}, "a newer": {2, 1}} {
		t.Run("no removal room for a member with "+how+" key of the group", func(t *testing.T) {
			w := shared(t, true)
			ok(t, "the group's next key", w.rekey("u_alice", grp))
			exec(t, w, `UPDATE group_key_holders SET version = ? WHERE group_id = ? AND user_id = 'u_bob'`, versions[0], grp)
			ok(t, "the calendar's next key", w.wrap("rotate", grp, versions[1]))
			ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
			noKeyLeft(t, w)
			full(t, "another key", w.rotate("u_alice"))
		})
	}
	t.Run("a member leaves while the calendar is taken from the group", func(t *testing.T) {
		w := shared(t, true)
		ok(t, "revoke", w.st.Calendars().DeleteGrant(ctx, "cal_alice", grp))
		ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
		exec(t, w, `UPDATE calendar_group_key_holders SET former = FALSE WHERE group_id = ?`, grp) // as a new grant does
		noKeyLeft(t, w)
		ok(t, "the key after bob", w.rotate("u_alice"))
	})
	t.Run("a new calendar sealed to a group key that who left has", func(t *testing.T) {
		w := shared(t, true)
		ok(t, "bob leaves", w.member("u_alice", grp, "remove"))
		db, q := store.DBForTest(w.st)
		create := func(id string, groupKey string) int {
			key, seed := mustHybridKey(t), []byte("seed")
			signer := contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: "u_alice", Version: "d"}
			var chain []byte
			if err := db.QueryRowContext(ctx, q(`SELECT record FROM calendar_chain_records WHERE calendar_id = 'cal_alice' AND chain = 'calendar' AND seq = 1`)).Scan(&chain); err != nil {
				t.Fatal(err)
			}
			rec, err := contentkey.DecodeRecord(chain)
			if err != nil {
				t.Fatal(err)
			}
			for i, f := range rec.Fields {
				if string(f) == "cal_alice" {
					rec.Fields[i] = []byte(id)
				}
			}
			_, wrap := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg), signer, key,
				[]byte("calendar"), []byte(id), []byte("1"), []byte("group"), []byte(grp), []byte(groupKey), sum32([]byte("x")), sum32(seed))
			ok(t, "create", w.st.E2EE().CreateSealedCalendar(ctx, store.DefaultOrg, &store.Calendar{ID: id, OwnerKind: "user", OwnerID: "u_alice", Slug: id},
				testMeta(t, id), rec.Encode(), wrap, seed, 50))
			n, err := store.RowCountForTest(w.st, "calendar_keys", "exposed = TRUE AND calendar_id = '"+id+"'")
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := create("cal_old", "1"); n != 1 {
			t.Errorf("sealed to the key bob has: %d marked", n)
		}
		if n := create("cal_new", "2"); n != 0 {
			t.Errorf("sealed to the next key: %d marked", n)
		}
	})
	// Whoever takes access away waits for a key being added, and then sees it too.
	away := maps.Clone(leave)
	away["the calendar's grant"] = func(t *testing.T, w world) error { return w.st.Calendars().DeleteGrant(ctx, "cal_alice", grp) }
	away["the group itself"] = func(t *testing.T, w world) error { return w.st.Groups().DeleteGroup(ctx, grp) }
	for how, out := range away {
		t.Run("a key added at the same time: "+how, func(t *testing.T) {
			w := shared(t, true)
			from(t, w, how)
			db, q := store.DBForTest(w.st)
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			postgres := q("?") != "?"
			if postgres { // as AppendChainRecord does
				if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('calendar-total', 0))`); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- out(t, w) }()
			select {
			case err := <-done:
				t.Errorf("did not wait: %v", err)
				done <- err
			case <-time.After(300 * time.Millisecond):
			}
			for _, stmt := range []string{
				`INSERT INTO calendar_keys (calendar_id, version, public_key, exposed) SELECT calendar_id, version + 1, public_key, FALSE FROM calendar_keys WHERE calendar_id = 'cal_alice' AND version = 6`,
				`INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, former)
SELECT calendar_id, version + 1, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, FALSE FROM calendar_group_key_holders WHERE calendar_id = 'cal_alice' AND version = 6`,
			} {
				if res, err := tx.ExecContext(ctx, q(stmt)); err != nil {
					t.Fatal(err)
				} else if n, _ := res.RowsAffected(); n != 1 {
					t.Fatalf("%d rows", n)
				}
			}
			ok(t, "the key", tx.Commit())
			ok(t, "bob's way out", <-done)
			n, err := store.RowCountForTest(w.st, "calendar_keys k", `k.calendar_id = 'cal_alice' AND k.version = 7 AND (k.exposed = TRUE
 OR EXISTS (SELECT 1 FROM calendar_group_key_holders h WHERE h.calendar_id = k.calendar_id AND h.version = k.version AND h.former = TRUE))`)
			if err != nil || n != 1 {
				t.Errorf("the new key: %d marked, %v", n, err)
			}
		})
	}
	// A calendar that belongs to a group has the same limits as the group's own keys.
	t.Run("a group's calendar", func(t *testing.T) {
		w := setup(t)
		store.SetKeyLimitsForTest(w.st, 4, 8, roomy, 1, 9, 9)
		exec(t, w, `UPDATE calendars SET owner_kind = 'group', owner_id = id WHERE id = 'cal_alice'`)
		full(t, "past the bytes", w.rotate("u_alice"))
		signers := func() string {
			t.Helper()
			db, q := store.DBForTest(w.st)
			rows, err := db.QueryContext(ctx, q(`SELECT signer FROM calendar_chain_records WHERE calendar_id = 'cal_alice' AND chain = 'calendar' ORDER BY seq`))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var all []string
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				all = append(all, s)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return strings.Join(all, " ")
		}
		store.SetKeyLimitsForTest(w.st, 4, 8, roomy, roomy, 9, 9) // key changes: 6, one person 3, removals 8
		ok(t, "bob's key", w.rotate("u_bob"))
		if got := signers(); got != "u_alice u_bob" { // stored with the record, before anything is counted
			t.Fatalf("signers %q", got)
		}
		for range 2 {
			ok(t, "bob's key", w.rotate("u_bob"))
		}
		full(t, "bob's 4th key", w.rotate("u_bob"))
		if got := signers(); got != "u_alice u_bob u_bob u_bob" {
			t.Fatalf("signers %q", got)
		}
		// Records of an earlier version have no signer. They count all the same.
		exec(t, w, `UPDATE calendar_chain_records SET signer = '' WHERE seq < 4`)
		full(t, "bob's 4th key", w.rotate("u_bob"))
		for range 2 {
			ok(t, "alice's key", w.rotate("u_alice"))
		}
		if got := signers(); got != "u_alice u_bob u_bob u_bob u_alice u_alice" {
			t.Fatalf("signers %q", got)
		}
		full(t, "a 7th key", w.rotate("u_carol"))
		exec(t, w, `INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed, former) VALUES ('cal_alice', 6, 'u_bob', ?, TRUE)`, []byte("seed"))
		ok(t, "the key after bob", w.rotate("u_alice"))

		// In bytes one person has half as well, wraps included.
		store.SetKeyLimitsForTest(w.st, 99, 99, 160_000, 240_000, 9, 9)
		exec(t, w, `UPDATE calendar_key_holders SET wrapper_id = 'u_bob', wrapped_seed = ?`, make([]byte, 20_000)) // of two versions
		for w.rotate("u_bob") == nil {
		}
		db, q := store.DBForTest(w.st)
		var n int64
		if err := db.QueryRowContext(ctx, q(`SELECT SUM(LENGTH(record)) FROM calendar_chain_records WHERE signer = 'u_bob'`)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 40_000 || n < 30_000 {
			t.Fatalf("bob wrote %d bytes, want just under 40,000", n)
		}
		ok(t, "alice's key", w.rotate("u_alice"))
	})
	t.Run("the last records only take access away", func(t *testing.T) {
		w := setup(t)
		store.SetKeyLimitsForTest(w.st, 2, 6, roomy, roomy, 9, 9)
		for range 3 {
			ok(t, "the calendar's next key", w.rotate("u_alice"))
		}
		full(t, "the 5th of 6 records, another key", w.rotate("u_alice"))
		ok(t, "share", w.grant("u_alice", "grant", "editor"))
		for range 5 {
			ok(t, "revoke", w.grant("u_alice", "revoke", ""))
		}
		full(t, "past the hard limit", w.grant("u_alice", "revoke", ""))
	})
	// Slots and previous keys never go away, so nobody may get past their number, not with two writes at once
	// either. Whoever is over it all the same can still take access away.
	t.Run("slots written at once", func(t *testing.T) {
		w := setup(t)
		ok(t, "a device", w.device("add", "d1"))
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 3, 3)
		release := func() {}
		if os.Getenv("KY_TEST_POSTGRES_DSN") != "" {
			// Every write waits for the account's row, so that they all go on at the same moment.
			db, q := store.DBForTest(w.st)
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, q(`SELECT 1 FROM users WHERE id = ? FOR UPDATE`), "u_alice"); err != nil {
				t.Fatal(err)
			}
			release = func() { time.Sleep(300 * time.Millisecond); tx.Rollback() }
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				s := store.E2EEKeySlot{UserID: "u_alice", SlotID: "s" + strconv.Itoa(i), Kind: "device", Wrapped: []byte{1}}
				if i%2 == 0 {
					w.st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, s)
				} else {
					w.st.E2EE().CreateAccountKeySlot(ctx, store.DefaultOrg, s)
				}
			})
			wg.Go(func() { w.prev(uint64(i + 1)) })
		}
		release()
		wg.Wait()
		for _, table := range []string{"key_slots", "account_previous_keys"} {
			if n, err := store.RowCountForTest(w.st, table, "user_id = 'u_alice'"); err != nil || n != 3 {
				t.Errorf("%s: %d rows %v, want 3", table, n, err)
			}
		}
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 1, 1)
		ok(t, "a revoke with three times the slots", w.device("revoke", "d1"))
	})
	// Whoever has every slot and every previous key can still take a device away and start again, with what
	// that needs. What it doesn't need gets no more room than otherwise.
	t.Run("a full account", func(t *testing.T) {
		w := setup(t)
		ok(t, "a device", w.device("add", "d1"))
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 3, 2)
		for _, id := range []string{"s1", "s2", "s3"} {
			if err := w.st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{UserID: "u_alice", SlotID: id, Kind: "device"}); err != nil {
				t.Fatal(err)
			}
		}
		ok(t, "a previous key", w.prev(1))
		ok(t, "a second", w.prev(2))
		full(t, "a revoke with a new slot", w.revoke("d1", []string{"s1", "s4"}, 0, 0))
		ok(t, "a revoke with its own slots and the old key", w.revoke("d1", []string{"s1", "s2", "s3"}, 3, 0))
		full(t, "another previous key alone", w.prev(4))
		ok(t, "the third again", w.prev(3))
		full(t, "a new identity with three slots", w.resetWith([]string{"n1", "n2", "n3"}, 0))
		ok(t, "a new identity with its slots and the old key", w.resetWith([]string{"s1", "n1", "n2"}, 4))
		for _, id := range []string{"s1", "n2"} {
			if err := w.st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{UserID: "u_alice", SlotID: id, Kind: "device", Wrapped: []byte{2}}); err != nil {
				t.Errorf("renewing slot %s past the limit: %v", id, err)
			}
		}
		full(t, "another slot", w.slot("s4", 10))
		full(t, "past twice as many previous keys", w.resetWith(nil, 5))
	})
	t.Run("renewing a slot past the ordinary bytes", func(t *testing.T) {
		w := setup(t)
		ok(t, "a slot", w.st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{UserID: "u_alice", SlotID: "s1", Kind: "device"}))
		store.SetKeyLimitsForTest(w.st, 99, 99, 100, roomy, 9, 9)
		ok(t, "the slot again", w.st.E2EE().UpsertAccountKeySlot(ctx, store.DefaultOrg, store.E2EEKeySlot{UserID: "u_alice", SlotID: "s1", Kind: "device", Wrapped: []byte{2}}))
	})
	t.Run("the room for removals is not for what comes along", func(t *testing.T) {
		w := setup(t)
		ok(t, "a device", w.device("add", "d1"))
		store.SetKeyLimitsForTest(w.st, 99, 99, 100, 100, 9, 9)
		full(t, "a revoke with 20 KB of pins", w.revoke("d1", nil, 0, 20_000))
		ok(t, "a revoke with small pins", w.revoke("d1", nil, 0, 1000))
		big := &store.E2EEPreviousKey{UserID: "u_alice", KeyVersion: 9, SealedSeed: make([]byte, 5<<10), Record: []byte("signed")}
		if err := w.st.E2EE().PutAccountPreviousKey(ctx, store.DefaultOrg, *big); !errors.Is(err, store.ErrObjectTooLarge) {
			t.Fatalf("a previous key of more than 4 KiB: %v, want ErrObjectTooLarge", err)
		}
		signer := contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: "u_alice", Version: "2"}
		add := func(kem []byte, id string) []byte {
			key := mustHybridKey(t)
			_, raw := mustSignRec(t, contentkey.TypeDevice, string(store.DefaultOrg), signer, key,
				[]byte("u_alice"), []byte("3"), w.deviceHead(), []byte("add"), []byte(id), kem, key.Public().Bytes(), []byte("bridge"), emptyV2List(t), emptyV2List(t))
			return raw
		}
		if err := w.resetWith(nil, 0, add(mustKemPub(t, 2), strings.Repeat("d", 4<<10))); !errors.Is(err, store.ErrObjectTooLarge) {
			t.Fatalf("a new identity with a device of more than 8 KiB: %v, want ErrObjectTooLarge", err)
		}
		ok(t, "a new identity with its device", w.resetWith(nil, 0, add(mustKemPub(t, 2), "d2")))
	})
	t.Run("a new calendar counts", func(t *testing.T) {
		w := setup(t)
		db, q := store.DBForTest(w.st)
		var wrap, chain []byte
		if err := db.QueryRowContext(ctx, q(`SELECT wrap_record FROM calendar_key_holders WHERE calendar_id = 'cal_alice'`)).Scan(&wrap); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, q(`SELECT record FROM calendar_chain_records WHERE calendar_id = 'cal_alice'`)).Scan(&chain); err != nil {
			t.Fatal(err)
		}
		// The first calendar's records under another ID: nothing but the server's limits looks at the signature.
		renamed := func(raw []byte) []byte {
			rec, err := contentkey.DecodeRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			for i, f := range rec.Fields {
				if string(f) == "cal_alice" {
					rec.Fields[i] = []byte("cal_other")
				}
			}
			return rec.Encode()
		}
		create := func() error {
			return w.st.E2EE().CreateSealedCalendar(ctx, store.DefaultOrg, &store.Calendar{ID: "cal_other", OwnerKind: "user", OwnerID: "u_alice", Slug: "other"},
				testMeta(t, "cal_other"), renamed(chain), renamed(wrap), []byte("seed"), 50)
		}
		store.SetKeyLimitsForTest(w.st, 99, 99, int64(len(chain)+len(wrap)+1000), roomy, 9, 9)
		full(t, "a second calendar", create())
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 9, 9)
		ok(t, "a second calendar", create())
	})
	// Each kind of wrap counts by itself: nothing else here is near the limit.
	t.Run("wraps alone count", func(t *testing.T) {
		w := setup(t)
		if err := w.st.Groups().CreateGroup(ctx, &store.Group{ID: "grp", DisplayName: "g", Source: store.GroupSourceLocal, OrgID: store.DefaultOrg}); err != nil {
			t.Fatal(err)
		}
		store.SetKeyLimitsForTest(w.st, 99, 99, 40_000, 40_000, 9, 9)
		ok(t, "a small slot", w.slot("s1", 10))
		ok(t, "the group's key", w.rekey("u_alice", "grp"))
		ok(t, "a member", w.member("u_alice", "grp", "add"))
		db, q := store.DBForTest(w.st)
		for _, stmt := range []string{
			`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('cal_alice', 1, 'u_bob', ?, 'u_alice', 'd', ?)`,
			`INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('grp', 1, 'u_bob', ?, 'u_other', 'd', ?)`,
		} {
			if _, err := db.ExecContext(ctx, q(stmt), make([]byte, 20_000), make([]byte, 20_000)); err != nil {
				t.Fatal(err)
			}
		}
		full(t, "a small slot, over by a calendar's wrap", w.slot("s2", 10))
		full(t, "a member, over by a group's wrap", w.member("u_alice", "grp", "add"))
	})
	t.Run("a group's wraps count", func(t *testing.T) {
		w := setup(t)
		g := &store.Group{ID: "grp", DisplayName: "g", Source: store.GroupSourceLocal, OrgID: store.DefaultOrg}
		if err := w.st.Groups().CreateGroup(ctx, g); err != nil {
			t.Fatal(err)
		}
		store.SetKeyLimitsForTest(w.st, 99, 99, 40_000, 40_000, 9, 9)
		ok(t, "a small slot", w.slot("s1", 10))
		db, q := store.DBForTest(w.st)
		if _, err := db.ExecContext(ctx, q(`INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('cal_alice', 1, ?, ?, 'u_alice', 'd', ?)`),
			g.ID, make([]byte, 20_000), make([]byte, 20_000)); err != nil {
			t.Fatal(err)
		}
		full(t, "a small slot", w.slot("s2", 10))

		// A group's own keys count for the group.
		key, hash := mustHybridKey(t), sum32([]byte("x"))
		_, raw := mustSignRec(t, contentkey.TypeChain, string(store.DefaultOrg), contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: "u_alice", Version: "d"}, key,
			[]byte("group"), []byte(g.ID), []byte("1"), []byte("1"), emptyV2List(t), []byte("create"), mustKemPub(t, 3), bindList(bindFields([]byte("account"), []byte("u_alice"), hash, []byte("no"))),
			bindList(bindFields([]byte("1"), []byte("account"), []byte("u_alice"), hash)), nil, nil)
		first := store.AppendChainRequest{ChainKind: "group", ScopeID: g.ID, Record: raw, ActorUserID: "u_alice"}
		store.SetKeyLimitsForTest(w.st, 99, 99, 1000, 1000, 9, 9)
		full(t, "a group's key", w.st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, first))
		store.SetKeyLimitsForTest(w.st, 99, 99, 40_000, 40_000, 9, 9)
		ok(t, "a group's key", w.st.E2EE().AppendChainRecord(ctx, store.DefaultOrg, first))
	})
	t.Run("the calendars' records and wraps count", func(t *testing.T) {
		w := setup(t)
		// setupE2EEStore made one calendar: its records alone are over this limit, an empty account is not.
		store.SetKeyLimitsForTest(w.st, 99, 99, 3000, 3000, 9, 9)
		full(t, "a small slot", w.slot("s1", 10))
	})
	t.Run("slots and previous keys", func(t *testing.T) {
		w := setup(t)
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 2, 1)
		ok(t, "two slots", w.slot("s1", 10))
		full(t, "a third", w.slot("s2", 10))
		ok(t, "the first again", w.slot("s1", 20))
		ok(t, "a previous key", w.prev(1))
		full(t, "a second", w.prev(2))
		ok(t, "the first again", w.prev(1))
		// A new identity may bring one more. A write that adds neither still works.
		ok(t, "a new identity", w.reset())
		ok(t, "the calendar's next key", w.rotate("u_alice"))
		ok(t, "a device", w.device("add", "d1"))
		full(t, "another slot", w.slot("s3", 10))
		store.SetKeyLimitsForTest(w.st, 99, 99, roomy, roomy, 9, 0)
		ok(t, "the calendar's next key, past the previous keys", w.rotate("u_alice"))
		full(t, "another previous key", w.prev(2))
	})
	t.Run("size", func(t *testing.T) {
		w := setup(t)
		ok(t, "128 KiB with its ID", w.slot("s1", 128<<10-2))
		if err := w.slot("s2", 128<<10-1); !errors.Is(err, store.ErrObjectTooLarge) {
			t.Fatalf("one byte more: %v, want ErrObjectTooLarge", err)
		}
	})
}
