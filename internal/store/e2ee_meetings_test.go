package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A server-written part's worker key is stored with the write only when the write's parts name
// it (EE15, a meeting's room link).
func TestE2EEWorkerKeyStoredOnlyForItsParts(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	wk, _ := contentkey.NewWorkerKey()
	other, _ := contentkey.NewWorkerKey()
	p, err := wk.SealV2(string(store.DefaultOrg), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "meeting"}, cal.ID, 1, "m1", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	obj := func(w store.WorkerWrap) *store.CalendarObject {
		return &store.CalendarObject{CalendarID: cal.ID, Name: "m1.ics", Component: "VEVENT", UID: "m1", Data: v2Skel("m1"),
			Sealed: sealed, WriterID: u.ID, WorkerKey: &w}
	}
	for name, w := range map[string]store.WorkerWrap{
		"a key no part names": {ID: other.ID, Version: 1, Wrapped: []byte("w")},
		"another version":     {ID: wk.ID, Version: 2, Wrapped: []byte("w")},
		"no wrap":             {ID: wk.ID, Version: 1},
	} {
		if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, obj(w), "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrInvalidParts) {
			t.Errorf("%s: %v, want ErrInvalidParts", name, err)
		}
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, obj(store.WorkerWrap{ID: wk.ID, Version: 1, Wrapped: []byte("w")}), "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Calendars().WorkerWraps(ctx, cal.ID, []string{wk.ID}); err != nil || string(got[wk.ID].Wrapped) != "w" {
		t.Fatalf("worker key: %+v %v", got, err)
	}
	// A key sealed to a version the calendar has not got (or no longer leads with) is refused.
	late, _ := contentkey.NewWorkerKey()
	lp, err := late.SealV2(string(store.DefaultOrg), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "meeting"}, cal.ID, 2, "m2", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	ls, _ := contentkey.EncodePartsV2([]contentkey.PartV2{lp})
	lo := &store.CalendarObject{CalendarID: cal.ID, Name: "m2.ics", Component: "VEVENT", UID: "m2", Data: v2Skel("m2"),
		Sealed: ls, WriterID: u.ID, WorkerKey: &store.WorkerWrap{ID: late.ID, Version: 2, Wrapped: []byte("w")}}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, lo, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrRotateRequired) {
		t.Fatalf("a worker key off the newest version: %v, want ErrRotateRequired", err)
	}
}

// export-org reads a leaving org's sealed data (it is how the org gets it), which the serving
// gate of E2EE() refuses; an org that does not exist stays refused either way.
func TestE2EEExportViewReadsAnOrgThatIsLeaving(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	if err := st.ApplyOrgs(ctx, "", []store.MirroredOrg{{ID: "org-leaving", Status: "deletion_scheduled", Revision: 1, Quotas: `{}`}}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().ListOrgGroups(ctx, "org-leaving"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the serving view read a leaving org: %v", err)
	}
	if _, err := st.E2EEExport().ListOrgGroups(ctx, "org-leaving"); err != nil {
		t.Fatalf("the export view refused a leaving org: %v", err)
	}
	if _, err := st.E2EEExport().ListOrgGroups(ctx, "org-nobody"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the export view read an org that does not exist: %v", err)
	}
}
