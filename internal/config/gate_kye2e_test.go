//go:build kye2e && !kyhosted

package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/hybridsig"
)

const taggedBuild = true

func gateRefusalWant() string { return ".test" }

func TestGateMatchesBuildTag(t *testing.T) {
	if multiTenantBuild != taggedBuild {
		t.Fatalf("multiTenantBuild = %v, want %v in kye2e build", multiTenantBuild, taggedBuild)
	}
}

func TestE2EBuildOpensMultiTenantAndRequiresTestIssuer(t *testing.T) {
	for _, good := range []string{"https://id.e2e.test", "https://ID.E2E.TEST:8443"} {
		t.Run("accepts_"+good, func(t *testing.T) {
			setMultiEnv(t, good)
			cfg, err := LoadFromEnv()
			if err != nil {
				t.Fatalf("LoadFromEnv: %v", err)
			}
			if cfg.Database.Tenancy != "multi" {
				t.Fatalf("Database.Tenancy = %q, want multi", cfg.Database.Tenancy)
			}
			if cfg.Database.StaffOrg != "00000000-0000-0000-0000-000000000099" {
				t.Fatalf("Database.StaffOrg = %q", cfg.Database.StaffOrg)
			}
			if cfg.SSO.KySignOnIssuer != good {
				t.Fatalf("KySignOnIssuer = %q, want %q", cfg.SSO.KySignOnIssuer, good)
			}
		})
	}

	for _, bad := range []string{
		"",
		"https://id.example",
		"http://id.e2e.test",
		"https://id.test.example",
		"https://test",
		"https://.test",
	} {
		t.Run("refuses_"+bad, func(t *testing.T) {
			setMultiEnv(t, bad)
			if cfg, err := LoadFromEnv(); err == nil || cfg != nil || !strings.Contains(err.Error(), ".test") {
				t.Fatalf("want .test refusal for %q, got cfg=%v err=%v", bad, cfg != nil, err)
			}
		})
	}

	// L20: multi mode has no inbound SCIM, so it starts without KY_SCIM_ENABLED or a token.
	t.Run("multi_needs_no_scim_token", func(t *testing.T) {
		setMultiEnv(t, "https://id.e2e.test")
		os.Unsetenv("KY_SCIM_ENABLED")
		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv: %v", err)
		}
		if cfg.SCIM.Enabled {
			t.Fatal("SCIM enabled by default in multi mode")
		}
	})

	t.Run("single_mode_refuses_real_issuer", func(t *testing.T) {
		t.Setenv("KY_DATA_DIR", t.TempDir())
		t.Setenv("KYDRIVE_TENANCY", "single")
		t.Setenv("KY_KYSIGNON_ISSUER", "https://id.example")
		if cfg, err := LoadFromEnv(); err == nil || cfg != nil || !strings.Contains(err.Error(), ".test") {
			t.Fatalf("want .test refusal in single mode, got cfg=%v err=%v", cfg != nil, err)
		}
	})

	t.Run("single_mode_allows_empty_or_test_issuer", func(t *testing.T) {
		for _, issuer := range []string{"", "https://id.e2e.test"} {
			t.Setenv("KY_DATA_DIR", t.TempDir())
			t.Setenv("KYDRIVE_TENANCY", "single")
			t.Setenv("KY_KYSIGNON_ISSUER", issuer)
			if _, err := LoadFromEnv(); err != nil {
				t.Fatalf("issuer %q: %v", issuer, err)
			}
		}
	})

	t.Run("installer_refuses_real_issuer", func(t *testing.T) {
		dir := t.TempDir()
		secret, token := filepath.Join(dir, "client"), filepath.Join(dir, "scim")
		for _, f := range []string{secret, token} {
			if err := os.WriteFile(f, []byte("private-"+filepath.Base(f)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		b := applysetup.Common{
			Schema:  applysetup.Schema,
			Service: "kydrive",
			SetupID: "271333e2-c221-4601-b249-563b3d828530",
			SSO: &applysetup.SSO{
				IssuerURL:        "https://identity.example.com",
				ClientID:         "drive",
				ClientSecretFile: secret,
				RedirectURI:      "https://drive.example.test/api/sso/kysignon/callback",
				SCIMTokenFile:    token,
			},
		}
		cfg := &Config{}
		cfg.Server.AppURL = "https://drive.example.test"
		cfg.SCIM.Enabled, cfg.SCIM.BearerToken = true, "private-scim"
		cfg.SSO.Enabled = true
		if err := ApplyInstallerConfiguration(cfg, b); err == nil || !strings.Contains(err.Error(), ".test") {
			t.Fatalf("want .test refusal from ApplyInstallerConfiguration, got %v", err)
		}
	})
}

// The event log is advisory: a hosted (multi-tenant) vault starts without a restart report URL
// (the report job warns and keeps reports queued), and takes one when set.
func TestHostedVaultStartsWithoutRestartReportURL(t *testing.T) {
	setMultiEnv(t, "https://id.e2e.test")
	seeds := make([]byte, hybridsig.SeedBytes+ed25519.SeedSize)
	rand.Read(seeds)
	file := filepath.Join(t.TempDir(), "publisher.key")
	if err := os.WriteFile(file, seeds, 0o600); err != nil {
		t.Fatal(err)
	}
	witness, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KYDRIVE_VAULT_PUBLISHER_KEY_FILE", file)
	t.Setenv("KYDRIVE_VAULT_WITNESS_KEY", base64.StdEncoding.EncodeToString(witness.Public().Bytes()))
	if cfg, err := LoadFromEnv(); err != nil || cfg.Vault.RestartReportURL != "" {
		t.Fatalf("hosted vault without a report URL: %v", err)
	}
	t.Setenv("KYDRIVE_VAULT_RESTART_REPORT_URL", "https://events.e2e.test/v1/kydrive")
	if cfg, err := LoadFromEnv(); err != nil || cfg.Vault.RestartReportURL == "" {
		t.Fatalf("hosted vault with a report URL: %v", err)
	}
}
