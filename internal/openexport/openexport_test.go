package openexport

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

func writeTestJSON(t *testing.T, dir, rel string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeSealedObject(t *testing.T, org string, key *ck.CalendarKey, name, uid, summary string) sealedexport.Object {
	t.Helper()
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:" + summary +
		"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	return sealedexport.Object{Name: name, UID: uid, Skeleton: sk, Sealed: sealed}
}

func buildTestArchive(t *testing.T, inline []sealedexport.Object, chunks [][]sealedexport.Object) (string, []byte) {
	t.Helper()
	const (
		org    = "default"
		userID = "usr_alice"
		calID  = "cal_alice"
	)
	_, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-alice", ClientKind: "bridge",
		DeviceSlotID: "sd-alice", RecoverySlotID: "sr-alice",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	pc := res.PersonalCalendar
	meta, err := pc.Key.SealCalendarMeta(org, "Alice", "")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"format":  sealedexport.Format,
		"members": []string{userID},
		"calendars": []map[string]any{{
			"id":     calID,
			"file":   calFile,
			"sealed": true,
		}},
	})
	var slotChain [][]byte
	var slots []sealedexport.Slot
	for _, s := range res.Slots {
		slotChain = append(slotChain, s.Descriptor.Encode())
		slots = append(slots, sealedexport.Slot{
			ID: s.Slot.ID, Kind: s.Slot.Kind, Wrapped: s.Wrapped, PublicKey: s.Slot.PublicKey,
			AccountWrap: s.AccountWrapBytes, AccountKeyVersion: 1, AccountWrapRecord: s.AccountWrap.Encode(),
		})
	}
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {
				Bundle: [][]byte{res.Bundle.Encode()},
				Device: [][]byte{res.DeviceRecord.Encode()},
				Slot:   slotChain,
			},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID:   userID,
		Username: "alice",
		Email:    "alice@example.com",
		Slots:    slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: pc.SelfWrapBytes, Record: pc.SelfWrapRecord.Encode(),
		}},
	})

	// Materialize objects signed under pc.Key.
	obj1 := makeSealedObject(t, org, pc.Key, "obj-1", "uid-1", "First event")
	obj2 := makeSealedObject(t, org, pc.Key, "obj-2", "uid-2", "Second event")
	resolve := func(src []sealedexport.Object) []sealedexport.Object {
		out := make([]sealedexport.Object, len(src))
		for i, o := range src {
			switch o.Name {
			case "$OBJ1":
				out[i] = obj1
			case "$OBJ1_RENAMED":
				cp := obj1
				cp.Name = "obj-1-copy"
				out[i] = cp
			case "$OBJ2":
				out[i] = obj2
			case "$OBJ2_SAME_NAME":
				cp := obj2
				cp.Name = obj1.Name
				out[i] = cp
			case "$OBJ1_MISMATCH_SKELETON":
				cp := obj1
				cp.Name = "obj-mismatch"
				cp.UID = "uid-declared-other"
				cp.Sealed = nil
				out[i] = cp
			default:
				out[i] = o
			}
		}
		return out
	}

	cal := sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		SealedMetadata: meta,
		Key:            [][]byte{pc.CreateRecord.Encode()},
		Objects:        resolve(inline),
		ExportedAt:     time.Now().UTC(),
	}
	for i, ch := range chunks {
		pf := sealedexport.CalendarsDir + "/cal_alice.parts/" + string(rune('a'+i)) + ".json"
		writeTestJSON(t, dir, pf, sealedexport.ObjectChunk{Objects: resolve(ch)})
		cal.ObjectFiles = append(cal.ObjectFiles, pf)
	}
	writeTestJSON(t, dir, calFile, cal)
	return dir, res.RecoverySecret
}

func TestOpenRejectsDuplicateObjectsAcrossChunks(t *testing.T) {
	t.Run("distinct chunks succeed", func(t *testing.T) {
		dir, secret := buildTestArchive(t, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ2"}},
		})
		res, err := Open(dir, secret)
		if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
			t.Fatalf("open valid chunks: %+v %v", res, err)
		}
		c := res[0].Calendars[0]
		if len(c.Problems) != 0 || c.Items != 2 {
			t.Fatalf("unexpected result: items=%d problems=%v", c.Items, c.Problems)
		}
		ics := string(c.ICS)
		if !strings.Contains(ics, "SUMMARY:First event") || !strings.Contains(ics, "SUMMARY:Second event") {
			t.Fatalf("missing opened events:\n%s", ics)
		}
	})

	t.Run("same object repeated in two differently named chunks", func(t *testing.T) {
		dir, secret := buildTestArchive(t, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1"}},
		})
		if _, err := Open(dir, secret); err == nil {
			t.Fatal("accepted replayed object across distinct chunks")
		}
	})

	t.Run("same object repeated with different name and same UID", func(t *testing.T) {
		dir, secret := buildTestArchive(t, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1_RENAMED"}},
		})
		if _, err := Open(dir, secret); err == nil {
			t.Fatal("accepted replayed object with renamed name across chunks")
		}
	})

	t.Run("same object repeated in inline and chunk", func(t *testing.T) {
		dir, secret := buildTestArchive(t, []sealedexport.Object{{Name: "$OBJ1"}}, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
		})
		if _, err := Open(dir, secret); err == nil {
			t.Fatal("accepted replayed object across inline and chunk")
		}
	})

	t.Run("different UIDs colliding on object name", func(t *testing.T) {
		dir, secret := buildTestArchive(t, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ2_SAME_NAME"}},
		})
		if _, err := Open(dir, secret); err == nil {
			t.Fatal("accepted duplicate object name across chunks")
		}
	})

	t.Run("mismatched declared UID rejected before merge", func(t *testing.T) {
		dir, secret := buildTestArchive(t, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1_MISMATCH_SKELETON"}},
		})
		res, err := Open(dir, secret)
		if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
			t.Fatalf("open: %+v %v", res, err)
		}
		c := res[0].Calendars[0]
		if len(c.Problems) != 1 || !strings.Contains(c.Problems[0], "does not match declared UID") {
			t.Fatalf("expected UID mismatch problem, got %v", c.Problems)
		}
		if c.Items != 1 {
			t.Fatalf("mismatched UID object was merged (items=%d)", c.Items)
		}
	})
}
