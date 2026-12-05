package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// F13: the staging vault browser origin opens only in the test build; a release build refuses
// it even with both vault keys configured.
func TestVaultBrowserOriginOnlyInTestBuild(t *testing.T) {
	HostedBase(t)
	if want := taggedBuild && !hostedBuild; vaultBrowserBuild != want { // the hosted build keeps it shut
		t.Fatalf("vaultBrowserBuild = %v, want %v", vaultBrowserBuild, want)
	}
	dir := t.TempDir()
	seeds := bytes.Repeat([]byte{1}, hybridsig.SeedBytes+ed25519.SeedSize)
	publisher := filepath.Join(dir, "publisher.key")
	if err := os.WriteFile(publisher, seeds, 0o600); err != nil {
		t.Fatal(err)
	}
	other := bytes.Repeat([]byte{2}, len(seeds))
	witness, err := hybridsig.FromSeeds(other[:hybridsig.SeedBytes], other[hybridsig.SeedBytes:])
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KY_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("KY_APP_URL", "https://drive.example.test")
	t.Setenv("KYDRIVE_VAULT_PUBLISHER_KEY_FILE", publisher)
	t.Setenv("KYDRIVE_VAULT_WITNESS_KEY", base64.StdEncoding.EncodeToString(witness.Public().Bytes()))
	t.Setenv("KYDRIVE_VAULT_BROWSER_ORIGIN", "https://editor.example.test")
	cfg, err := LoadFromEnv()
	if vaultBrowserBuild {
		if err != nil || cfg.Vault.BrowserOrigin != "https://editor.example.test" {
			t.Fatalf("test build: cfg %v, err %v", cfg != nil, err)
		}
		return
	}
	if err == nil || cfg != nil || !strings.Contains(err.Error(), "KYDRIVE_VAULT_BROWSER_ORIGIN is not available in this release") {
		t.Fatalf("release build: want refusal, got cfg=%v err=%v", cfg != nil, err)
	}
}
