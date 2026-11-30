package config

import "testing"

func TestSSOEmailDomainConfig(t *testing.T) {
	for _, invalid := range []string{"*.suite.test", "https://suite.test", "suite.test,", "-bad.test", "first@test", "é.test"} {
		if _, err := parseSSOEmailDomains(invalid); err == nil {
			t.Errorf("accepted invalid DNS name %q", invalid)
		}
	}
	if got, err := parseSSOEmailDomains(" Suite.Test , xn--bcher-kva.test "); err != nil || got != "suite.test,xn--bcher-kva.test" {
		t.Fatalf("canonical domains: %q, %v", got, err)
	}
}
