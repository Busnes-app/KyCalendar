// Package readsecret reads one secret line for the offline commands, without showing it on a
// terminal.
package readsecret

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
)

// maxLineBytes bounds the line, a recovery code or a passphrase, so a long piped line is refused
// instead of being buffered whole.
const maxLineBytes = 256

func readLine(r io.Reader, what string) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, maxLineBytes+1)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if len(line) > maxLineBytes {
		return "", fmt.Errorf("%s input is longer than %d bytes", what, maxLineBytes)
	}
	return line, nil
}

// lineFallback is used on platforms without platform-specific terminal echo control:
// it refuses interactive character-device input (so the secret cannot be echoed on screen)
// while keeping piped/redirected stdin working.
func lineFallback(stdin *os.File, what string) (string, error) {
	fi, err := stdin.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect stdin: %w", err)
	}
	if fi.Mode()&os.ModeCharDevice != 0 {
		return "", fmt.Errorf("refusing to read %s from an interactive terminal on this platform (terminal echo cannot be disabled); pipe or redirect stdin instead", what)
	}
	return readLine(stdin, what)
}
