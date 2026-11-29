//go:build kyhosted

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// main refuses, before any command runs, what config.HostedCommand refuses.
func TestHostedBuildMain(t *testing.T) {
	if args := os.Getenv("KYCALENDAR_HOSTED_MAIN"); args != "" {
		os.Args = append([]string{"kycalendar"}, strings.Fields(args)...)
		main()
		return
	}
	for _, c := range []struct{ args, tenancy, want string }{
		{"apply-setup", "multi", "apply-setup: not available in this hosted build"},
		{"init-admin", "multi", "init-admin: not available in this hosted build"},
		{"version", "", "this is a hosted build: KYCALENDAR_TENANCY=multi is required"},
		{"version", "multi", "kycalendar "},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostedBuildMain$")
		cmd.Env = append(os.Environ(), "KYCALENDAR_HOSTED_MAIN="+c.args, "KYCALENDAR_TENANCY="+c.tenancy)
		out, err := cmd.CombinedOutput()
		if refused := c.tenancy == "" || c.args != "version"; refused != (err != nil) || !strings.Contains(string(out), c.want) {
			t.Errorf("%s (tenancy %q): err %v, output %q, want %q", c.args, c.tenancy, err, out, c.want)
		}
	}
}
