//go:build !kye2e && !kyhosted

package config

// multiTenantBuild is false in every release build. Only the suite end-to-end run builds with
// -tags kye2e (docs/superpowers/specs/2026-11-24-multi-tenant-e2e-design.md, Mechanism), and
// the private hosted build with -tags kyhosted (gate_hosted.go).
const multiTenantBuild = false

// hostedBuild is false outside the private hosted build.
const hostedBuild = false
