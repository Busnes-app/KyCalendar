//go:build kyhosted

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// main refuses, before any command runs, what config.HostedCommand refuses: commands a hosted
// build doesn't have, and any KYCALENDAR_TENANCY but multi. With both right it runs.
func TestHostedBuildMain(t *testing.T) {
	if args, ok := os.LookupEnv("KYCALENDAR_HOSTED_MAIN"); ok {
		os.Args = append([]string{"kycalendar"}, strings.Fields(args)...)
		main()
		return
	}
	run := func(args, tenancy string) ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostedBuildMain$")
		cmd.Env = append(os.Environ(), "KYCALENDAR_HOSTED_MAIN="+args, "KYCALENDAR_TENANCY="+tenancy)
		return cmd.CombinedOutput()
	}
	for _, c := range []struct{ args, tenancy, want string }{
		{"apply-setup", "multi", "apply-setup: not available in this hosted build"},
		{"init-admin", "multi", "init-admin: not available in this hosted build"},
		{"version", "", "this is a hosted build: KYCALENDAR_TENANCY=multi is required"},
		{"version", "single", "this is a hosted build: KYCALENDAR_TENANCY=multi is required"},
		{"-e2ee", "multi", "-e2ee: not available in this hosted build"},
	} {
		if out, err := run(c.args, c.tenancy); err == nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%s (tenancy %q): err %v, output %q, want %q", c.args, c.tenancy, err, out, c.want)
		}
	}
	if out, err := run("version", "multi"); err != nil || strings.Contains(string(out), "hosted build") {
		t.Errorf("version (tenancy multi): err %v, output %q, want it to run", err, out)
	}
}

// TestHostedBuildOpensNoSlot proves that the hosted server binary links no slot-opening,
// wrap-opening, decryption, or legacy KCP1 symbol (E2EE spec P2e, EE2, EE11).
func TestHostedBuildOpensNoSlot(t *testing.T) {
	checkBinaryOpensNoSlot(t, "-tags", "kyhosted")
}

// TestHostedBuildForbiddenImports proves that the hosted server binary imports no removed
// CalDAV, go-webdav, app-password, or server-side MCP packages (Option 2 Cleanup-2a).
func TestHostedBuildForbiddenImports(t *testing.T) {
	checkServerForbiddenImports(t, "-tags", "kyhosted")
}
