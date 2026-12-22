//go:build !linux && !darwin

package main

// renameNoReplace refuses an existing destination by claiming it first; this platform has no
// atomic no-replace rename wired here.
func renameNoReplace(from, to string) error { return renameClaimed(from, to) }
