//go:build kyhosted

package main

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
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

// slotOpeners are the functions that turn a slot secret into an account key. The hosted build
// must link none of them: only clients open slots (EE2, EE11).
var slotOpeners = []string{"OpenSlot", "OpenAccount", "PassphraseKEK", "SecretKEK"}

// The hosted build has no code path that opens a slot (E2EE spec
// docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md, build plan "P2" tests: "the
// hosted build has no code path that opens a slot"). It can't pass while the at-rest server's
// unlock (internal/store/content.go) is linked; P8 removes it ("P8, migration and claims").
// Hosted startup stays refused until then (TestHostedBuildMain).
func TestHostedBuildOpensNoSlot(t *testing.T) {
	if os.Getenv("KYCALENDAR_CHECK_HOSTED_SLOTS") == "" {
		t.Skip("until P8 removes server-side slot unlock from the hosted build (E2EE spec, build plan P2 tests and P8); " +
			"KYCALENDAR_CHECK_HOSTED_SLOTS=1 runs it")
	}
	// A test binary is stripped, so build the hosted server itself and read its symbols.
	bin := filepath.Join(t.TempDir(), "kycalendar")
	if out, err := exec.Command("go", "build", "-tags", "kyhosted", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build the hosted server: %v\n%s", err, out)
	}
	f, err := elf.Open(bin)
	if err != nil {
		t.Fatalf("read the hosted server's symbols: %v", err)
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	for _, sym := range syms {
		for _, fn := range slotOpeners {
			if sym.Name == "github.com/Busnes-app/kycalendar/internal/contentkey."+fn {
				t.Errorf("the hosted build links %s", sym.Name)
			}
		}
	}
}
