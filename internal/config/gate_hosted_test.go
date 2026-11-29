//go:build kyhosted

package config_test

import (
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/config"
)

// hostedEnv sets a complete multi-tenant environment under the production issuer.
func hostedEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for k, v := range multiEnv(t) {
		t.Setenv(k, v)
	}
	t.Setenv("KY_KYSIGNON_ISSUER", "https://id.zentri.me")
}

// The hosted build serves exactly the compiled-in issuer hosts, nothing near them. Like kye2e
// it opens the last gate (multiTenantStartup; ky-kubernetes docs/HOSTED-BUILD.md, point 4).
func TestHostedBuildIssuer(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"https://id.zentri.me":             true,
		"https://id.zentri.me/":            true,
		"https://ID.Zentri.ME":             true,
		"https://id.staging.zentri.me":     true,
		"https://id.e2e.test":              false,
		"https://zentri.me":                false,
		"https://evil.id.zentri.me":        false,
		"https://id.zentri.me.example.com": false,
		"https://id.zentri.me:8443":        false,
		"https://id.zentri.me:443":         false,
		"https://id.zentri.me:":            false,
		"http://id.zentri.me":              false,
		"https://user@id.zentri.me":        false,
		"https://id.zentri.me/realm":       false,
		"https://id.zentri.me?x=1":         false,
		"https://id.zentri.me#x":           false,
		"://bad":                           false,
	} {
		t.Run(issuer, func(t *testing.T) {
			hostedEnv(t)
			t.Setenv("KY_KYSIGNON_ISSUER", issuer)
			cfg, err := config.LoadFromEnv()
			if ok && (err != nil || !cfg.Tenancy.Multi) {
				t.Errorf("got %v, want a multi-tenant configuration", err)
			}
			if !ok && (err == nil || !strings.Contains(err.Error(), "this is a hosted build: the issuer must be https://id.zentri.me or https://id.staging.zentri.me")) {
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
	for _, args := range [][]string{nil, {"version"}, {"purge-org", "-h"}, {"advance-storage-sequence"}, {"export-org"}, {"accept-replica-config"}} {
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
