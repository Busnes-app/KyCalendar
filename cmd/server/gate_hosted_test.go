//go:build kyhosted

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// main refuses, before any command runs, what config.HostedCommand refuses: until P8 builds
// client-side E2EE, that is everything, the server included, whatever the flags.
func TestHostedBuildMain(t *testing.T) {
	const noE2EE = "hosted KyCalendar requires client-side E2EE, which is not built yet"
	if args, ok := os.LookupEnv("KYCALENDAR_HOSTED_MAIN"); ok {
		os.Args = append([]string{"kycalendar"}, strings.Fields(args)...)
		main()
		return
	}
	for _, c := range []struct{ args, tenancy, want string }{
		{"apply-setup", "multi", "apply-setup: not available in this hosted build"},
		{"init-admin", "multi", "init-admin: not available in this hosted build"},
		{"version", "", "this is a hosted build: KYCALENDAR_TENANCY=multi is required"},
		{"", "multi", noE2EE},
		{"version", "multi", noE2EE},
		{"purge-org -h", "multi", noE2EE},
		{"export-org --e2ee=true", "multi", noE2EE},
		{"-e2ee", "multi", "-e2ee: not available in this hosted build"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostedBuildMain$")
		cmd.Env = append(os.Environ(), "KYCALENDAR_HOSTED_MAIN="+c.args, "KYCALENDAR_TENANCY="+c.tenancy)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%s (tenancy %q): err %v, output %q, want %q", c.args, c.tenancy, err, out, c.want)
		}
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
