package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// objectHTTP is the S3 client's transport; nil is the library's default. Tests set it.
var objectHTTP *http.Client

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

// asked says what was done when the storage failed. Only what may work later is an ErrRestoreMarks: no
// connection, no answer in time, 429 and 5xx. A refusal (403), a bucket that isn't there (404) or an answer that
// can't be read stays as it is until somebody changes something.
func asked(what string, err error) error {
	var answer *s3.Error
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &answer) && (answer.StatusCode == 0 || answer.StatusCode == http.StatusTooManyRequests || answer.StatusCode >= 500) {
		return fmt.Errorf("%w: %s: %w", store.ErrRestoreMarks, what, err)
	}
	return fmt.Errorf("the object storage (KYCALENDAR_S3_*) refuses to %s: %w", what, err)
}

func (m *RestoreMarks) Highest(ctx context.Context, cell, id string) (int64, error) {
	marks, err := m.of(ctx, m.prefix(cell)+id+"/")
	if err != nil || len(marks) == 0 {
		return 0, err
	}
	return slices.Max(slices.Collect(maps.Values(marks))), nil
}

// of is the marks below prefix, by their keys.
func (m *RestoreMarks) of(ctx context.Context, prefix string) (map[string]int64, error) {
	marks := map[string]int64{}
	for next := ""; ; {
		page, err := m.client.ListObjects(ctx, prefix, next)
		if err != nil {
			return nil, asked("list the restore marks", err)
		}
		for _, o := range page.Objects {
			mark, err := strconv.ParseInt(o.Key[strings.LastIndex(o.Key, "/")+1:], 10, 64)
			if err != nil || mark < 1 {
				return nil, errors.New("a restore mark in the object storage is not a number")
			}
			marks[o.Key] = mark
		}
		if next = page.Next; next == "" {
			return marks, nil
		}
	}
}

func (m *RestoreMarks) Any(ctx context.Context, cell string) (bool, error) {
	marks, err := m.of(ctx, m.prefix(cell))
	for _, mark := range marks {
		if mark != store.FirstRestoreMark {
			return true, nil
		}
	}
	return false, err
}

// Set writes the mark and then removes the lower ones, with a plain delete: a hosted key may not
// delete versions. Once the mark is there, one that stays is only untidy: the highest counts, and the next mark
// tries again.
func (m *RestoreMarks) Set(ctx context.Context, cell, id string, mark int64) error {
	prefix := m.prefix(cell) + id + "/"
	if _, err := m.client.Put(ctx, prefix+strconv.FormatInt(mark, 10), strings.NewReader(""), 0); err != nil {
		return asked("take a restore mark", err)
	}
	marks, err := m.of(ctx, prefix)
	for key, old := range marks {
		if old < mark {
			if _, err = m.client.Delete(ctx, key, ""); err != nil && !errors.Is(err, s3.ErrNotFound) {
				break
			}
			err = nil
		}
	}
	if err != nil {
		log.Printf("[BACKUP] older restore marks stay in the object storage: %s", store.LogText(err))
	}
	return nil
}
