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

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// A hosted (multi-tenant) vault must name the fleet monitor's event log for restart reports.
func TestHostedVaultRequiresRestartReportURL(t *testing.T) {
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
	if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_VAULT_RESTART_REPORT_URL") {
		t.Fatalf("hosted vault without a report URL: %v", err)
	}
	t.Setenv("KYDRIVE_VAULT_RESTART_REPORT_URL", "https://events.e2e.test/v1/kydrive")
	if cfg, err := LoadFromEnv(); err != nil || cfg.Vault.RestartReportURL == "" {
		t.Fatalf("hosted vault with a report URL: %v", err)
	}
}
