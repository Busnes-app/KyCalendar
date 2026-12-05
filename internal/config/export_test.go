package config

// OpenMultiTenantGateForTest lets LoadFromEnv return a complete multi-tenant configuration.
func OpenMultiTenantGateForTest() func() {
	multiTenantStartup = true
	return func() { multiTenantStartup = false }
}

// TestIssuer is testIssuer, which only the end-to-end test build calls.
var TestIssuer = testIssuer

// OpenHostedE2EEGateForTest lets a hosted build start as if client-side E2EE were built.
func OpenHostedE2EEGateForTest() func() {
	hostedSealedStartup = true
	return func() { hostedSealedStartup = false }
}
