package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Test hooks: syncExportPath makes one file or folder durable, and beforeExportPublish runs
// between syncing the finished export and moving it into place.
var (
	syncExportPath      = syncPath
	beforeExportPublish func()
)

// publishExport makes the finished export in tmp durable and moves it to dir, which must still not
// exist. Every file and folder is synced before the move and dir's parent after it, so a reported
// export survives a power cut. A failure is a failed export: nothing is left at dir, and the
// caller removes tmp.
func publishExport(tmp, dir string) error {
	if err := filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return syncExportPath(p)
	}); err != nil {
		return fmt.Errorf("sync export before publishing: %w", err)
	}
	if beforeExportPublish != nil {
		beforeExportPublish()
	}
	if err := renameNoReplace(tmp, dir); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("the output directory must not exist yet: %s", dir)
		}
		return err
	}
	if err := syncExportPath(filepath.Dir(dir)); err != nil {
		_ = os.RemoveAll(dir)
		return fmt.Errorf("sync %s after publishing (the export was removed; run it again): %w", filepath.Dir(dir), err)
	}
	return nil
}

// syncPath flushes one file or folder to stable storage (F_FULLFSYNC on macOS).
func syncPath(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// renameChecked is the rename for filesystems and platforms without an atomic no-replace rename:
// it refuses an existing dir, leaving only the moment between the check and the rename.
func renameChecked(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(from, to)
}
