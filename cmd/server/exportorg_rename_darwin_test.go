package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The filesystem tests run on supports RENAME_EXCL, so renameNoReplace's atomic path, not only
// its renameClaimed fallback, is what TestRenameNoReplaceRefusesAnEmptyFolder covers.
func TestRenameNoReplaceUsesRenamexNpHere(t *testing.T) {
	d := t.TempDir()
	from, to := filepath.Join(d, "from"), filepath.Join(d, "to")
	for _, p := range []string{from, to} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.RenamexNp(from, to, unix.RENAME_EXCL); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("renamex_np(RENAME_EXCL) onto a folder = %v, want EEXIST: this filesystem leaves the atomic path untested", err)
	}
}
