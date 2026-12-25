//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package readsecret

import (
	"io"
	"os"
)

// Line reads one line from redirected stdin.
func Line(stdin *os.File, _ io.Writer, what string) (string, error) {
	return lineFallback(stdin, what)
}
