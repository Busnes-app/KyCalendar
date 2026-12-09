package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A hosted booking hold is taken only in the browser-sealed shape at the calendar's newest key
// version, and its confirmation moves exactly the hold's parts, under its UID, into the event with
// the hold's worker key (EE14).
func TestE2EEHostedBookingGuards(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	org := string(store.DefaultOrg)
	bt := &store.BookingType{ID: "bt_s", UserID: u.ID, Slug: "s", Title: "30m", Zone: "UTC", CalendarID: cal.ID, Windows: "[]", Enabled: true, DurationMin: 30}
	if err := st.Bookings().CreateType(ctx, bt, 10); err != nil {
		t.Fatal(err)
	}
	ok := func([][]byte, []*store.Booking) error { return nil }
	now := time.Now().Unix()
	uid := strings.Repeat("ab", 16)
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	seal := func(w *contentkey.WorkerKey, v uint32, prov string) []byte {
		p, err := w.SealV2(org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: prov}, cal.ID, v, uid, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := contentkey.EncodePartsV2([]contentkey.PartV2{p})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	good := func() *store.Booking {
		hold, err := wk.SealBookingHold(org, cal.ID, 1, uid, "Visitor", "note")
		if err != nil {
			t.Fatal(err)
		}
		return &store.Booking{ID: uid, UID: uid, TypeID: bt.ID, UserID: u.ID, Email: "v@example.net", EmailHash: "h", ConfirmHash: "c",
			ManageHash: strings.Repeat("0", 64), CalendarID: cal.ID, Start: now + 3600, End: now + 5400, ExpiresAt: now + 600,
			KeyVersion: 1, WorkerID: wk.ID, WrappedSeed: []byte("wrap"), SealedHold: hold, SealedParts: seal(wk, 1, "booking"),
			SealedCopy: []byte("copy"), SealedMail: []byte("mail"), MailKeyVersion: 1}
	}
	other, _ := contentkey.NewWorkerKey()
	for name, edit := range map[string]func(*store.Booking){
		"a plaintext name":            func(b *store.Booking) { b.Name = "Visitor" },
		"parts under another key":     func(b *store.Booking) { b.SealedParts = seal(other, 1, "booking") },
		"parts of another provenance": func(b *store.Booking) { b.SealedParts = seal(wk, 1, "client") },
		"a plaintext hold":            func(b *store.Booking) { b.SealedHold = []byte("Visitor") },
		"no mail payload":             func(b *store.Booking) { b.SealedMail = nil },
		"no booker copy":              func(b *store.Booking) { b.SealedCopy = nil },
		"no access hash":              func(b *store.Booking) { b.ManageHash = "" },
		"an oversized copy":           func(b *store.Booking) { b.SealedCopy = make([]byte, contentkey.MaxBookingCopy+1) },
	} {
		b := good()
		edit(b)
		if err := st.Bookings().Hold(ctx, b, now, now, now+7200, 5, ok); !errors.Is(err, store.ErrPlaintextRefused) {
			t.Errorf("hold with %s: %v, want ErrPlaintextRefused", name, err)
		}
	}
	stale := good()
	stale.KeyVersion, stale.SealedParts = 2, seal(wk, 2, "booking")
	stale.SealedHold, _ = wk.SealBookingHold(org, cal.ID, 2, uid, "Visitor", "")
	if err := st.Bookings().Hold(ctx, stale, now, now, now+7200, 5, ok); !errors.Is(err, store.ErrRotateRequired) {
		t.Errorf("hold at a version the calendar doesn't have: %v, want ErrRotateRequired", err)
	}
	elsewhere := good()
	elsewhere.CalendarID = "cal_other"
	if err := st.Bookings().Hold(ctx, elsewhere, now, now, now+7200, 5, ok); !errors.Is(err, store.ErrRotateRequired) {
		t.Errorf("hold for a calendar that isn't the type's: %v, want ErrRotateRequired", err)
	}

	b := good()
	if err := st.Bookings().Hold(ctx, b, now, now, now+7200, 5, ok); err != nil {
		t.Fatalf("sealed hold: %v", err)
	}
	obj := func(sealed []byte, objUID string) *store.CalendarObject {
		return &store.CalendarObject{CalendarID: cal.ID, Name: uid + ".ics", Component: "VEVENT", UID: objUID, Data: v2Skel(objUID),
			Sealed: sealed, WriterID: u.ID, FirstStart: now + 3600}
	}
	for name, o := range map[string]*store.CalendarObject{
		"other parts": obj(seal(wk, 1, "booking"), uid),
		"another UID": obj(b.SealedParts, "other-uid"),
	} {
		if err := st.Bookings().Confirm(ctx, b.ID, now, now, now+7200, ok, o, b.ManageHash, store.OwnerLimits{}, nil); !errors.Is(err, store.ErrInvalidParts) {
			t.Errorf("confirm with %s: %v, want ErrInvalidParts", name, err)
		}
	}
	if err := st.Bookings().Confirm(ctx, b.ID, now, now, now+7200, ok, obj(b.SealedParts, uid), "other", store.OwnerLimits{}, nil); !errors.Is(err, store.ErrInvalidParts) {
		t.Errorf("confirm with another access hash: %v, want ErrInvalidParts", err)
	}
	if err := st.Bookings().Confirm(ctx, b.ID, now, now, now+7200, ok, obj(b.SealedParts, uid), b.ManageHash, store.OwnerLimits{}, nil); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	wraps, err := st.Calendars().WorkerWraps(ctx, cal.ID, []string{wk.ID})
	if err != nil || wraps[wk.ID].Version != 1 || string(wraps[wk.ID].Wrapped) != "wrap" {
		t.Fatalf("worker key after confirm: %+v %v", wraps, err)
	}
	got, err := st.Bookings().Get(ctx, b.ID)
	if err != nil || got.Status != store.BookingConfirmed || got.Email != "" || got.SealedHold != nil || got.SealedParts != nil ||
		got.SealedMail != nil || got.WrappedSeed != nil || string(got.SealedCopy) != "copy" {
		t.Fatalf("confirmed row: %+v %v", got, err)
	}
	if err := st.Bookings().Cancel(ctx, b.ID, store.OwnerLimits{}, nil); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if wraps, err := st.Calendars().WorkerWraps(ctx, cal.ID, []string{wk.ID}); err != nil || len(wraps) != 0 {
		t.Fatalf("worker key after cancel: %+v %v", wraps, err)
	}
}
