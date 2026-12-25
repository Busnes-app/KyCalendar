package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/kycalendar/internal/config"
)

// RestoreMarks keeps the restore marks (store.RestoreMarks) in a multi-tenant install's bucket, each an
// object of its own, "<app>/cells/<storage cell>/platform/restore/<id>/<mark>". The highest counts:
// storage may carry out a write long after its sender gave up, and a later mark must stand then.
type RestoreMarks struct {
	client *s3.Client
	app    string
}

// NewRestoreMarks is the marks in objects.
func NewRestoreMarks(objects config.ObjectStorageConfig) (*RestoreMarks, error) {
	c := objects.S3()
	c.HTTP = objectHTTP
	client, err := s3.New(c)
	if err != nil {
		return nil, err
	}
	return &RestoreMarks{client, objects.Prefix}, nil
}

func (m *RestoreMarks) prefix(cell string) string {
	return m.app + "/cells/" + cell + "/platform/restore/"
}

func (m *RestoreMarks) Highest(ctx context.Context, cell, id string) (int64, error) {
	marks, err := m.of(ctx, cell, id)
	if err != nil || len(marks) == 0 {
		return 0, err
	}
	return slices.Max(marks), nil
}

func (m *RestoreMarks) of(ctx context.Context, cell, id string) (marks []int64, err error) {
	prefix := m.prefix(cell) + id + "/"
	for next := ""; ; {
		page, err := m.client.ListObjects(ctx, prefix, next)
		if err != nil {
			return nil, fmt.Errorf("list the restore marks in the object storage: %w", err)
		}
		for _, o := range page.Objects {
			mark, err := strconv.ParseInt(strings.TrimPrefix(o.Key, prefix), 10, 64)
			if err != nil || mark < 1 {
				return nil, errors.New("a restore mark in the object storage is not a number")
			}
			marks = append(marks, mark)
		}
		if next = page.Next; next == "" {
			return marks, nil
		}
	}
}

func (m *RestoreMarks) Any(ctx context.Context, cell string) (bool, error) {
	page, err := m.client.ListObjects(ctx, m.prefix(cell), "")
	if err != nil {
		return false, fmt.Errorf("list the restore marks in the object storage: %w", err)
	}
	return len(page.Objects) > 0, nil
}

// Set writes the mark and then removes the lower ones, with a plain delete: a hosted key may not
// delete versions.
func (m *RestoreMarks) Set(ctx context.Context, cell, id string, mark int64) error {
	key := func(mark int64) string { return m.prefix(cell) + id + "/" + strconv.FormatInt(mark, 10) }
	if _, err := m.client.Put(ctx, key(mark), strings.NewReader(""), 0); err != nil {
		return fmt.Errorf("write the restore mark to the object storage: %w", err)
	}
	marks, err := m.of(ctx, cell, id)
	if err != nil {
		return err
	}
	for _, old := range marks {
		if old < mark {
			if _, err := m.client.Delete(ctx, key(old), ""); err != nil && !errors.Is(err, s3.ErrNotFound) {
				return fmt.Errorf("remove an old restore mark from the object storage: %w", err)
			}
		}
	}
	return nil
}
