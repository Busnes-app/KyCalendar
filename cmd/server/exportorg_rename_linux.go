package main

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, refusing to replace anything at to, even an empty folder,
// which a plain rename would. Filesystems without RENAME_NOREPLACE use renameChecked.
func renameNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	switch {
	case errors.Is(err, unix.EEXIST):
		return fs.ErrExist
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP):
		return renameChecked(from, to)
	}
	return err
}
