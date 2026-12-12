//go:build linux

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"golang.org/x/sys/unix"
)

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	t.Cleanup(func() { _ = ptmx.Close() })
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pty: %v", err)
	}
	num, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pty number: %v", err)
	}
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", num), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/pts/%d: %v", num, err)
	}
	t.Cleanup(func() { _ = pts.Close() })
	return ptmx, pts
}

// Interactive terminal input must disable echo so the recovery code never appears in terminal
// output or recordings, and restore echo before returning.
func TestReadRecoveryCodeHidesTerminalEcho(t *testing.T) {
	ptmx, pts := openPTY(t)
	orig, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("get termios: %v", err)
	}
	if orig.Lflag&unix.ECHO == 0 {
		orig.Lflag |= unix.ECHO
		if err := unix.IoctlSetTermios(int(pts.Fd()), unix.TCSETS, orig); err != nil {
			t.Fatalf("enable echo on pty: %v", err)
		}
	}

	const want = "ABCD-EFGH-JKLM-NPQR-STUVW-XYZ23"
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := readRecoveryCode(pts, pts)
		done <- result{line, err}
	}()

	// Wait until echo is disabled and the prompt has been written on the PTY.
	var captured bytes.Buffer
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 256)
	for !strings.Contains(captured.String(), "Recovery code:") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for prompt; captured=%q", captured.String())
		}
		_ = ptmx.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := ptmx.Read(buf)
		if n > 0 {
			captured.Write(buf[:n])
		}
		if err != nil && !os.IsTimeout(err) {
			t.Fatalf("read prompt from pty: %v", err)
		}
	}

	if _, err := ptmx.Write([]byte(want + "\n")); err != nil {
		t.Fatalf("write code to pty: %v", err)
	}

	var res result
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readRecoveryCode timed out on PTY")
	}
	if res.err != nil {
		t.Fatalf("readRecoveryCode: %v", res.err)
	}
	if got := strings.TrimSpace(res.line); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Verify echo was restored on the terminal before closing the slave side.
	after, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("get restored termios: %v", err)
	}
	if after.Lflag&unix.ECHO == 0 {
		t.Fatal("terminal ECHO was not restored after reading recovery code")
	}

	// Drain any remaining PTY output (e.g. the trailing newline) and verify the code never echoed.
	_ = pts.Close()
	for {
		_ = ptmx.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := ptmx.Read(buf)
		if n > 0 {
			captured.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	out := captured.String()
	for _, secretPart := range []string{want, "ABCD", "EFGH", "JKLM", "NPQR", "STUVW", "XYZ23"} {
		if strings.Contains(out, secretPart) {
			t.Fatalf("recovery code fragment %q appeared in PTY output: %q", secretPart, out)
		}
	}

	t.Run("fallback rejects interactive char device", func(t *testing.T) {
		fptmx, fpts := openPTY(t)
		// Pre-load input so a broken fallback that reads the PTY fails fast rather than hanging.
		if _, err := fptmx.Write([]byte(want + "\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := readRecoveryCodeFallback(fpts); err == nil {
			t.Fatal("fallback accepted interactive PTY input without disabling echo")
		}
	})

	t.Run("fallback accepts redirected pipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := w.WriteString(want + "\n"); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		got, err := readRecoveryCodeFallback(r)
		if err != nil {
			t.Fatalf("readRecoveryCodeFallback(pipe): %v", err)
		}
		if strings.TrimSpace(got) != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// Redirected (non-terminal) input retains buffered reading without prompting.
func TestReadRecoveryCodeFromPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const want = "ABCD-EFGH-JKLM-NPQR-STUVW-XYZ23"
	if _, err := w.WriteString(want + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	var stderr bytes.Buffer
	got, err := readRecoveryCode(r, &stderr)
	if err != nil {
		t.Fatalf("readRecoveryCode(pipe): %v", err)
	}
	if strings.TrimSpace(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("redirected input wrote unexpected stderr: %q", stderr.String())
	}
}

// Pressing Ctrl+C (SIGINT) at the recovery-code prompt must restore terminal echo before exiting
// so the user's shell is not left in no-echo mode.
func TestCommandRestoresTerminalEchoOnSIGINT(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "kycalendar-open-export")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	ptmx, pts := openPTY(t)
	orig, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("get termios: %v", err)
	}
	if orig.Lflag&unix.ECHO == 0 {
		orig.Lflag |= unix.ECHO
		if err := unix.IoctlSetTermios(int(pts.Fd()), unix.TCSETS, orig); err != nil {
			t.Fatalf("enable echo on pty: %v", err)
		}
	}

	key, err := hybridsig.Generate()
	if err != nil {
		t.Fatalf("generate export key: %v", err)
	}
	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(key.Public()), 0o600); err != nil {
		t.Fatalf("write pubkey: %v", err)
	}
	cmd := exec.Command(bin, "-in", t.TempDir(), "-out", filepath.Join(t.TempDir(), "out"), "-export-key", pubPath, "-recovery-code", "-")
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Wait until the prompt has been printed (echo is now disabled).
	var captured bytes.Buffer
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 256)
	for !strings.Contains(captured.String(), "Recovery code:") {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("timed out waiting for prompt; captured=%q", captured.String())
		}
		_ = ptmx.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := ptmx.Read(buf)
		if n > 0 {
			captured.Write(buf[:n])
		}
		if err != nil && !os.IsTimeout(err) {
			_ = cmd.Process.Kill()
			t.Fatalf("read prompt: %v", err)
		}
	}

	during, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("get termios during prompt: %v", err)
	}
	if during.Lflag&unix.ECHO != 0 {
		_ = cmd.Process.Kill()
		t.Fatal("ECHO was still enabled while waiting at recovery-code prompt")
	}

	// Send Ctrl+C (ETX) through the PTY so the line discipline delivers SIGINT.
	if _, err := ptmx.Write([]byte{0x03}); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("write Ctrl+C: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected non-zero exit after SIGINT")
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("command did not exit after Ctrl+C")
	}

	after, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("get termios after SIGINT: %v", err)
	}
	if after.Lflag&unix.ECHO == 0 {
		t.Fatal("terminal ECHO remained disabled after Ctrl+C")
	}
}
