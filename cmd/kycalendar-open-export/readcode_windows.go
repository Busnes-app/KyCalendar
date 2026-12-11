//go:build windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"

	"golang.org/x/sys/windows"
)

func readRecoveryCode(stdin *os.File, stderr io.Writer) (string, error) {
	h := windows.Handle(stdin.Fd())
	var orig uint32
	if err := windows.GetConsoleMode(h, &orig); err != nil {
		return readLine(stdin)
	}
	noEcho := (orig &^ windows.ENABLE_ECHO_INPUT) | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	if err := windows.SetConsoleMode(h, noEcho); err != nil {
		signal.Stop(sigCh)
		return "", fmt.Errorf("disable console echo: %w", err)
	}

	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			_ = windows.SetConsoleMode(h, orig)
		})
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-sigCh:
			restore()
			if stderr != nil {
				_, _ = io.WriteString(stderr, "\n")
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
