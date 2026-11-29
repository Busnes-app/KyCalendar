//go:build kye2e && !kyhosted

package config

// multiTenantBuild opens multi-tenant startup in the suite end-to-end build only; that build
// also refuses any issuer outside .test (testIssuer).
const multiTenantBuild = true

// hostedBuild is false in the test build.
const hostedBuild = false
