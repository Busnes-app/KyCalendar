package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
)

// hostedIssuerHosts are the only issuers a hosted build serves (ky-kubernetes
// docs/HOSTED-BUILD.md): production and the qualification cell. Exact hosts, no suffixes.
var hostedIssuerHosts = []string{"id.krotri.app", "id.staging.krotri.app"}

// hostedCommands are what a hosted build runs besides the server: the multi-tenant maintenance
// commands. The others act on a single-tenant install or its local accounts.
var hostedCommands = []string{"purge-org", "advance-storage-sequence", "export-org", "export-signing-key", "accept-replica-config", "version"}

// errHostedMode: a hosted build has no single-tenant mode to fall back to.
var errHostedMode = errors.New("this is a hosted build: KYCALENDAR_TENANCY=multi is required")

// sealedModeComplete says client-side E2EE is built (calendar E2EE spec, P8). Owner decision D2
// (5 Dec 2026): hosted Calendar does not run without it, so P8 sets this true and nothing else
// can: a const, so no environment, flag or -ldflags -X reaches it.
const sealedModeComplete = false

// hostedSealedStartup is sealedModeComplete; only tests open it (export_test.go).
var hostedSealedStartup = sealedModeComplete

var errHostedNoE2EE = errors.New("this is a hosted build: hosted KyCalendar requires client-side E2EE, which is not built yet")

// hostedStart refuses a hosted start without KYCALENDAR_TENANCY=multi or without sealed mode.
func hostedStart() error {
	if os.Getenv("KYCALENDAR_TENANCY") != "multi" {
		return errHostedMode
	}
	if !hostedSealedStartup {
		return errHostedNoE2EE
	}
	return nil
}

// hostedIssuer refuses anything but exactly https://<a hosted issuer host>.
func hostedIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Opaque != "" ||
		!slices.Contains(hostedIssuerHosts, strings.ToLower(u.Hostname())) {
		return fmt.Errorf("KY_KYSIGNON_ISSUER: this is a hosted build: the issuer must be https://%s, got %q",
			strings.Join(hostedIssuerHosts, " or https://"), issuer)
	}
	return nil
}

// HostedCommand refuses, in a hosted build, every command but the server and hostedCommands,
// every KYCALENDAR_TENANCY but multi, and everything until sealed mode is built. args are
// os.Args[1:]. Elsewhere it allows everything.
func HostedCommand(args []string) error {
	if !hostedBuild {
		return nil
	}
	if len(args) > 0 && !slices.Contains(hostedCommands, args[0]) {
		return fmt.Errorf("%s: not available in this hosted build", args[0])
	}
	return hostedStart()
}
