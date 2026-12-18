package config_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

// TestVaultGatewayKey: the gateway key needs the vault keys and a 32-byte Ed25519 key.
func TestVaultGatewayKey(t *testing.T) {
	config.HostedBase(t)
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
	public, _, _ := ed25519.GenerateKey(nil)
	key := base64.StdEncoding.EncodeToString(public)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KYDRIVE_VAULT_GATEWAY_KEY", key)
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("gateway key accepted without vault keys")
	}
	t.Setenv("KYDRIVE_VAULT_PUBLISHER_KEY_FILE", file)
	t.Setenv("KYDRIVE_VAULT_WITNESS_KEY", base64.StdEncoding.EncodeToString(witness.Public().Bytes()))
	config.HostedWitness(t)
	cfg, err := config.LoadFromEnv()
	if err != nil || !bytes.Equal(cfg.Vault.Gateway, public) {
		t.Fatalf("gateway key not loaded: %v", err)
	}
	t.Setenv("KYDRIVE_VAULT_GATEWAY_KEY", key[:20])
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("short gateway key accepted")
	}
}
