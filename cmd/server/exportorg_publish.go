package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Test hooks: syncExportPath makes one file or folder durable, beforeExportPublish runs between
// syncing the finished export and moving it into place, removeExport deletes a published export
// whose parent could not be synced, and beforeClaimedRename runs inside renameClaimed between
// claiming the name and renaming onto it.
var (
	syncExportPath      = syncPath
	beforeExportPublish func()
	removeExport        = os.RemoveAll
	beforeClaimedRename func(to string)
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
		if rerr := removeExport(dir); rerr != nil {
			return fmt.Errorf("sync %s after publishing: %w; removing the export also failed (%v), so %s may still be there: delete it, then run the export again", filepath.Dir(dir), err, rerr, dir)
		}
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

// renameClaimed is the rename for filesystems and platforms without an atomic no-replace rename.
// It first claims to with an exclusive mkdir, which fails if anything is there, a symlink
// included, and then renames from onto that empty folder. rename(2) replaces only an empty folder
// or a symlink that took the claim's place, never a file or a folder with content, and two exports
// cannot both claim one name. A crash between the two steps leaves at most an empty folder, which
// no reader takes for an archive.
func renameClaimed(from, to string) error {
	if err := os.Mkdir(to, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fs.ErrExist
		}
		return err
	}
	if beforeClaimedRename != nil {
		beforeClaimedRename(to)
	}
	// syscall.Rename is rename(2) itself: os.Rename refuses any existing folder with its own
	// check first, which would refuse the claim.
	if err := syscall.Rename(from, to); err != nil {
		if fi, lerr := os.Lstat(to); lerr == nil && fi.IsDir() {
			_ = os.Remove(to) // the empty claim; a folder with content is not removed
		}
		return err
	}
	return nil
}
