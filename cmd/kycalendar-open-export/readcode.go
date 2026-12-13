package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
)

func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return line, nil
}

// readRecoveryCodeFallback is used on platforms without platform-specific terminal echo control:
// it refuses interactive character-device input (so the recovery code cannot be echoed on screen)
// while keeping piped/redirected stdin working.
func readRecoveryCodeFallback(stdin *os.File) (string, error) {
	fi, err := stdin.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect stdin: %w", err)
	}
	if fi.Mode()&os.ModeCharDevice != 0 {
		return "", errors.New("refusing to read recovery code from an interactive terminal on this platform (terminal echo cannot be disabled); pipe or redirect stdin instead")
	}
	return readLine(stdin)
}
