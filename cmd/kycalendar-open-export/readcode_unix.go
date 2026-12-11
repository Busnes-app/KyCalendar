//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// readRecoveryCode reads one line from stdin. When stdin is a terminal it disables echo for the
// read so the recovery code does not appear on screen or in terminal recordings, and restores the
// terminal state before returning. Redirected input uses buffered reading without prompting.
func readRecoveryCode(stdin *os.File, stderr io.Writer) (string, error) {
	fd := int(stdin.Fd())
	orig, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return readLine(stdin)
	}
	noEcho := *orig
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	noEcho.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &noEcho); err != nil {
		return "", fmt.Errorf("disable terminal echo: %w", err)
	}
	defer func() {
		_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, orig)
	}()
	if stderr != nil {
		_, _ = io.WriteString(stderr, "Recovery code: ")
	}
	line, readErr := readLine(stdin)
	if stderr != nil {
		_, _ = io.WriteString(stderr, "\n")
	}
	return line, readErr
}

func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return line, nil
}
