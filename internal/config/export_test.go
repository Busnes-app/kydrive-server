package config

import "testing"

// HostedBase gives a test the hosted build's minimum valid environment (multi mode with a Krotri
// issuer) in that build; elsewhere it does nothing.
func HostedBase(t *testing.T) {
	t.Helper()
	if hostedBuild {
		setMultiEnv(t, "https://id.krotri.app")
	}
}

// HostedWitness sets, in the hosted build, the pinned witness a multi-tenant install with vault
// keys requires. Call it after the vault keys.
func HostedWitness(t *testing.T) {
	t.Helper()
	if hostedBuild {
		t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
		t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", "6jKUUBdA90EVAg/UJzfluNw+IUNP/rz2UxWl68eRGEY=")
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
