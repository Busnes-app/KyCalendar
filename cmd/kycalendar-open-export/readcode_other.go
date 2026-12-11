//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package main

import (
	"io"
	"os"
)

func readRecoveryCode(stdin *os.File, _ io.Writer) (string, error) {
	return readRecoveryCodeFallback(stdin)
}
