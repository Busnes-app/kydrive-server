package config_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

// vaultKeys sets both vault keys in the environment.
func vaultKeys(t *testing.T) {
	t.Helper()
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
}

// TestVaultWitnessURL: the web vault's witness is an HTTPS origin (loopback HTTP only in
// development) and needs both vault keys.
func TestVaultWitnessURL(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "requires vault publisher and witness keys") {
		t.Fatalf("witness URL without vault keys: %v", err)
	}
	vaultKeys(t)
	for _, c := range []struct{ env, raw, want string }{
		{"production", "https://Witness.Example.test:443/", "https://witness.example.test"},
		{"production", "https://witness.example.test:8443", "https://witness.example.test:8443"},
		{"development", "http://localhost:18970", "http://localhost:18970"},
		{"production", "http://localhost:18970", ""},
		{"development", "http://witness.example.test", ""},
		{"production", "https://witness.example.test/v1", ""},
		{"production", "https://witness.example.test?x=1", ""},
		{"production", "https://user@witness.example.test", ""},
		{"production", "https://witness.example.test/#x", ""},
		{"production", "witness.example.test", ""},
	} {
		t.Setenv("KY_ENV", c.env)
		t.Setenv("KY_SESSION_SECRET", strings.Repeat("s", 32))
		t.Setenv("KY_SCIM_ENABLED", "false")
		t.Setenv("KYDRIVE_VAULT_WITNESS_URL", c.raw)
		cfg, err := config.LoadFromEnv()
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%s %q accepted as %q", c.env, c.raw, cfg.Vault.WitnessURL)
		case c.want == "" && !strings.Contains(err.Error(), "KYDRIVE_VAULT_WITNESS_URL"):
			t.Errorf("%s %q: unnamed refusal %v", c.env, c.raw, err)
		case c.want != "" && (err != nil || cfg.Vault.WitnessURL != c.want):
			t.Errorf("%s %q: got %v, %v; want %q", c.env, c.raw, cfg, err, c.want)
		}
	}
}

// TestKeyStewardRefusesToStart: the Enterprise Key Steward is not built, so a configuration
// that asks for it refuses to start with a readable reason instead of running without it.
func TestKeyStewardRefusesToStart(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for _, off := range []string{"", "off"} {
		t.Setenv("KYDRIVE_KEY_STEWARD", off)
		if _, err := config.LoadFromEnv(); err != nil {
			t.Fatalf("KYDRIVE_KEY_STEWARD=%q: %v", off, err)
		}
	}
	vaultKeys(t)
	for _, on := range []string{"on", "true", "OFF", "https://steward.example.test", "kyidentity"} {
		t.Setenv("KYDRIVE_KEY_STEWARD", on)
		cfg, err := config.LoadFromEnv()
		if cfg != nil || err == nil || !strings.Contains(err.Error(), "Enterprise Key Steward is not built") {
			t.Fatalf("KYDRIVE_KEY_STEWARD=%q: cfg %v, err %v", on, cfg != nil, err)
		}
	}
}
