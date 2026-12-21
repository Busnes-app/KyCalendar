//go:build !linux && !darwin

package main

// renameNoReplace refuses an existing destination; this platform has no atomic no-replace rename
// wired here.
func renameNoReplace(from, to string) error { return renameChecked(from, to) }
