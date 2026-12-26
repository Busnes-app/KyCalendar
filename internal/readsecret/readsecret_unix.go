//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package readsecret

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Line reads one line from stdin, asking for what. When stdin is a terminal it disables echo for the
// read so the secret does not appear on screen or in terminal recordings, and restores the
// terminal state before returning or exiting on SIGINT/SIGTERM. Redirected input uses buffered
// reading without prompting.
func Line(stdin *os.File, stderr io.Writer, what string) (string, error) {
	fd := int(stdin.Fd())
	orig, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return readLine(stdin, what)
	}
	noEcho := *orig
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	noEcho.Iflag |= unix.ICRNL

	// Arm signal handling before disabling echo so Ctrl+C / SIGTERM cannot leave the terminal in
	// no-echo mode even if it arrives immediately after tcsetattr.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &noEcho); err != nil {
		signal.Stop(sigCh)
		return "", fmt.Errorf("disable terminal echo: %w", err)
	}

	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, orig)
		})
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case sig := <-sigCh:
			restore()
			if stderr != nil {
				_, _ = io.WriteString(stderr, "\n")
			}
			signal.Reset(sig)
			if s, ok := sig.(syscall.Signal); ok {
				_ = syscall.Kill(os.Getpid(), s)
			}
			os.Exit(130)
		case <-stopWatch:
		}
	}()
	defer func() {
		signal.Stop(sigCh)
		close(stopWatch)
		<-watchDone
		restore()
	}()

	if stderr != nil {
		_, _ = io.WriteString(stderr, what+": ")
	}
	line, readErr := readLine(stdin, what)
	if stderr != nil {
		_, _ = io.WriteString(stderr, "\n")
	}
	return line, readErr
}
