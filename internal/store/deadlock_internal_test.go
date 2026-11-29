package store

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A write PostgreSQL picks as a deadlock victim runs again whole, a bounded number of times;
// any other error is returned at once.
func TestRetryDeadlock(t *testing.T) {
	deadlock := &pgconn.PgError{Code: "40P01"}
	for name, c := range map[string]struct {
		fails     int
		err       error
		calls     int
		wantError bool
	}{
		"deadlock once":   {1, deadlock, 2, false},
		"deadlock always": {9, deadlock, deadlockAttempts, true},
		"other error":     {9, errors.New("boom"), 1, true},
		"unique conflict": {9, &pgconn.PgError{Code: "23505"}, 1, true},
	} {
		calls := 0
		_, err := retryDeadlock(func() (int, error) {
			calls++
			if calls <= c.fails {
				return 0, c.err
			}
			return 1, nil
		})
		if calls != c.calls || (err != nil) != c.wantError {
			t.Errorf("%s: %d calls, err %v", name, calls, err)
		}
	}
}
