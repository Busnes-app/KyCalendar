package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The filesystem tests run on supports RENAME_NOREPLACE, so renameNoReplace's atomic path, not
// only its renameClaimed fallback, is what TestRenameNoReplaceRefusesAnEmptyFolder covers.
func TestRenameNoReplaceUsesRenameat2Here(t *testing.T) {
	d := t.TempDir()
	from, to := filepath.Join(d, "from"), filepath.Join(d, "to")
	for _, p := range []string{from, to} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("renameat2(RENAME_NOREPLACE) onto a folder = %v, want EEXIST: this filesystem leaves the atomic path untested", err)
	}
}
