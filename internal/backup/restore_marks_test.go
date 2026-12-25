package backup_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
)

// The highest mark counts, whichever was written last; lower ones go; every database and every storage
// cell has marks of its own, beside the cell's backups.
func TestRestoreMarks(t *testing.T) {
	fake, objects := newFakeS3(t)
	checkRestoreMarks(t, objects)
	kept, _ := fake.copies("kycalendar/")
	var keys []string
	for k := range kept {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"kycalendar/cells/c1/platform/restore/db1/12", "kycalendar/cells/c1/platform/restore/db1/9", "kycalendar/cells/c1/platform/restore/db2/3"}; !slices.Equal(keys, want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
	marks, err := backup.NewRestoreMarks(objects)
	if err != nil {
		t.Fatal(err)
	}
	fake.failPut = true
	if err := marks.Set(t.Context(), "c1", "db1", 20); err == nil {
		t.Fatal("a mark that was not written")
	}
}

// TestRestoreMarksAgainstS3 is the same on CI's object store.
func TestRestoreMarksAgainstS3(t *testing.T) {
	objects, proxy := realS3(t)
	objects.Prefix = "kycalendar-marks"
	c := objects.S3()
	c.HTTP = proxy.Client()
	client, err := s3.New(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.DeletePrefix(context.Background(), objects.Prefix+"/") })
	checkRestoreMarks(t, objects)
}

func checkRestoreMarks(t *testing.T, objects config.ObjectStorageConfig) {
	t.Helper()
	ctx := context.Background()
	marks, err := backup.NewRestoreMarks(objects)
	if err != nil {
		t.Fatal(err)
	}
	want := func(cell, id string, mark int64, anyMark bool) {
		t.Helper()
		got, err := marks.Highest(ctx, cell, id)
		if err != nil || got != mark {
			t.Fatalf("%s/%s: %d %v, want %d", cell, id, got, err, mark)
		}
		if found, err := marks.Any(ctx, cell); err != nil || found != anyMark {
			t.Fatalf("any mark in %s: %t %v", cell, found, err)
		}
	}
	want("c1", "db1", 0, false)
	for _, mark := range []int64{8, 10, 12, 9} { // 9 arrives late
		if err := marks.Set(ctx, "c1", "db1", mark); err != nil {
			t.Fatal(err)
		}
	}
	want("c1", "db1", 12, true)
	want("c1", "db2", 0, true)
	want("c2", "db1", 0, false)
	if err := marks.Set(ctx, "c1", "db2", 3); err != nil {
		t.Fatal(err)
	}
	want("c1", "db2", 3, true)
	want("c1", "db1", 12, true)
	want("c1", "db", 0, true) // no prefix of another name
}
