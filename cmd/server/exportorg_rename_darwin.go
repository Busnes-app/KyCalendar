package main

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, refusing to replace anything at to, even an empty folder,
// which a plain rename would. Filesystems without RENAME_EXCL use renameClaimed.
func renameNoReplace(from, to string) error {
	err := unix.RenamexNp(from, to, unix.RENAME_EXCL)
	switch {
	case errors.Is(err, unix.EEXIST):
		return fs.ErrExist
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EINVAL):
		return renameClaimed(from, to)
	}
	return err
}
