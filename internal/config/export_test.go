package config

import "testing"

// HostedBase gives a test the hosted build's minimum valid environment (multi mode with a Krotri
// issuer) in that build; elsewhere it does nothing.
func HostedBase(t *testing.T) {
	t.Helper()
	if hostedBuild {
		setMultiEnv(t, "https://id.krotri.app")
		// A hosted vault must report restarts (TestHostedVaultRequiresRestartReportURL).
		t.Setenv("KYDRIVE_VAULT_RESTART_REPORT_URL", "https://events.krotri.test/v1/kydrive")
	}
}

// SingleTenantOnly skips, in the hosted build, a test of what only a single-tenant install
// has; that build refuses single mode before anything else (TestHostedBuildMode).
func SingleTenantOnly(t *testing.T) {
	t.Helper()
	if hostedBuild {
		t.Skip("single-tenant behaviour: the hosted build refuses single mode")
	}
}
