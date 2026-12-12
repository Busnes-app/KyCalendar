//go:build kyhosted

package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/config"
)

// hostedVars sets a complete multi-tenant environment under the production issuer.
func hostedVars(t *testing.T) {
	t.Helper()
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for k, v := range multiEnv(t) {
		t.Setenv(k, v)
	}
	t.Setenv("KY_KYSIGNON_ISSUER", "https://id.krotri.app")
}

// hostedEnv is hostedVars with the E2EE gate open, as P8 will open it, so the tests below see
// what the hosted build checks after it.
func hostedEnv(t *testing.T) {
	t.Helper()
	hostedVars(t)
	t.Cleanup(config.OpenHostedE2EEGateForTest())
}

// Until P8 builds client-side E2EE the hosted build refuses to start (owner decision D2): the
// server and every command, whatever else is set. Every KY* name the code reads, and a few a
// bypass might guess, are set to true and 1; none opens it.
func TestHostedBuildRefusesWithoutE2EE(t *testing.T) {
	const want = "this is a hosted build: hosted KyCalendar requires client-side E2EE, which is not built yet"
	names := map[string]bool{"KYCALENDAR_E2EE": true, "KYCALENDAR_SEALED": true, "KY_E2EE": true, "KY_SEALED_MODE": true,
		"KYCALENDAR_ALLOW_UNSEALED": true, "KY_ALLOW_UNSEALED": true}
	ident := regexp.MustCompile(`"(KY[A-Z0-9_]*)"`)
	for _, glob := range []string{"*.go", "../../cmd/server/*.go", "../*/*.go"} {
		files, _ := filepath.Glob(glob)
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range ident.FindAllSubmatch(b, -1) {
				names[string(m[1])] = true
			}
		}
	}
	if !names["KY_DB_DSN"] || !names["KYCALENDAR_STAFF_ORG_ID"] {
		t.Fatalf("found only %d names; the source scan is broken", len(names))
	}
	for _, v := range []string{"true", "1"} {
		t.Run(v, func(t *testing.T) {
			hostedVars(t)
			for k := range names {
				if k != "KYCALENDAR_TENANCY" {
					t.Setenv(k, v)
				}
			}
			if _, err := config.LoadFromEnv(); err == nil || err.Error() != want {
				t.Errorf("LoadFromEnv: got %v, want %q", err, want)
			}
			for _, args := range [][]string{nil, {"version"}, {"purge-org"}, {"export-org"}, {"export-signing-key"}, {"advance-storage-sequence"}, {"accept-replica-config"}} {
				if err := config.HostedCommand(args); err == nil || err.Error() != want {
					t.Errorf("%v: got %v, want %q", args, err, want)
				}
			}
		})
	}
}

// The hosted build serves exactly the compiled-in issuer hosts, nothing near them. Like kye2e
// it opens the last gate (multiTenantStartup; ky-kubernetes docs/HOSTED-BUILD.md, point 4).
func TestHostedBuildIssuer(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"https://id.krotri.app":             true,
		"https://id.krotri.app/":            true,
		"https://ID.Krotri.APP":             true,
		"https://id.staging.krotri.app":     true,
		"https://id.e2e.test":               false,
		"https://krotri.app":                false,
		"https://evil.id.krotri.app":        false,
		"https://id.krotri.app.example.com": false,
		"https://id.krotri.app:8443":        false,
		"https://id.krotri.app:443":         false,
		"https://id.krotri.app:":            false,
		"http://id.krotri.app":              false,
		"https://user@id.krotri.app":        false,
		"https://id.krotri.app/realm":       false,
		"https://id.krotri.app?x=1":         false,
		"https://id.krotri.app#x":           false,
		"://bad":                            false,
	} {
		t.Run(issuer, func(t *testing.T) {
			hostedEnv(t)
			t.Setenv("KY_KYSIGNON_ISSUER", issuer)
			cfg, err := config.LoadFromEnv()
			if ok && (err != nil || !cfg.Tenancy.Multi) {
				t.Errorf("got %v, want a multi-tenant configuration", err)
			}
			if !ok && (err == nil || !strings.Contains(err.Error(), "this is a hosted build: the issuer must be https://id.krotri.app or https://id.staging.krotri.app")) {
				t.Errorf("got %v, want the hosted issuer refusal", err)
			}
		})
	}
}

// The suite moved from Zentri to Krotri (2 Dec 2026): the old issuer hosts are refused.
func TestHostedBuildRefusesZentri(t *testing.T) {
	for _, issuer := range []string{"https://id.zentri.me", "https://id.zentri.me/", "https://id.staging.zentri.me"} {
		t.Run(issuer, func(t *testing.T) {
			hostedEnv(t)
			t.Setenv("KY_KYSIGNON_ISSUER", issuer)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "this is a hosted build: the issuer must be") {
				t.Errorf("got %v, want the hosted issuer refusal", err)
			}
		})
	}
}

// The hosted build has no single-tenant mode: unset, empty, single or anything else stops it,
// for the server and for every command, before anything else is read.
func TestHostedBuildMode(t *testing.T) {
	const want = "this is a hosted build: KYCALENDAR_TENANCY=multi is required"
	for _, mode := range []string{"unset", "", "single", "Multi", "multi "} {
		t.Run(mode, func(t *testing.T) {
			hostedEnv(t)
			t.Setenv("KYCALENDAR_TENANCY", mode)
			if mode == "unset" {
				os.Unsetenv("KYCALENDAR_TENANCY")
			}
			if _, err := config.LoadFromEnv(); err == nil || err.Error() != want {
				t.Errorf("LoadFromEnv: got %v, want %q", err, want)
			}
			for _, args := range [][]string{nil, {"version"}, {"purge-org"}} {
				if err := config.HostedCommand(args); err == nil || err.Error() != want {
					t.Errorf("%v: got %v, want %q", args, err, want)
				}
			}
		})
	}
}

// In multi mode the hosted build runs the server and the multi-tenant maintenance commands;
// every command that acts on a single-tenant install or its local accounts is refused.
func TestHostedBuildCommands(t *testing.T) {
	hostedEnv(t)
	for _, args := range [][]string{nil, {"version"}, {"purge-org", "-h"}, {"advance-storage-sequence"}, {"export-org"}, {"export-signing-key"}, {"accept-replica-config"}} {
		if err := config.HostedCommand(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, cmd := range []string{"apply-setup", "init-admin", "create-user", "reset-password", "rename-user", "backup-drill",
		"export-capsule", "deposit", "restore", "restore-reset", "migrate-postgres", "-addr", "unknown"} {
		if err := config.HostedCommand([]string{cmd}); err == nil || err.Error() != cmd+": not available in this hosted build" {
			t.Errorf("%s: got %v, want the hosted refusal", cmd, err)
		}
	}
}
