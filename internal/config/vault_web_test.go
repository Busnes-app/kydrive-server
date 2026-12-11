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

// TestCryptPadOrigins pins the CryptPad main and sandbox origin settings: both require vault
// keys, both must be set together as distinct canonical HTTPS origins (loopback HTTP in
// development only) separate from KY_APP_URL, and wildcards or malformed values are refused.
func TestCryptPadOrigins(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_APP_URL", "https://drive.example.test")
	t.Setenv("KY_SESSION_SECRET", strings.Repeat("s", 32))
	t.Setenv("KY_SCIM_ENABLED", "false")
	t.Setenv("KY_ENV", "production")

	// Neither set: allowed and empty.
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Vault.CryptPadOrigin != "" || cfg.Vault.CryptPadSandboxOrigin != "" {
		t.Fatalf("unset cryptpad: cfg=%v err=%v", cfg != nil, err)
	}

	// Refused without vault keys.
	t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", "https://pad.example.test")
	t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", "https://sandbox.example.test")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "require vault publisher and witness keys") {
		t.Fatalf("cryptpad without vault keys: %v", err)
	}

	vaultKeys(t)
	// Valid canonical HTTPS origins.
	t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", "https://Pad.Example.Test:443/")
	t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", "https://Sandbox.Example.Test:8443")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatalf("valid cryptpad origins: %v", err)
	}
	if cfg.Vault.CryptPadOrigin != "https://pad.example.test" || cfg.Vault.CryptPadSandboxOrigin != "https://sandbox.example.test:8443" {
		t.Fatalf("canonicalized = (%q, %q)", cfg.Vault.CryptPadOrigin, cfg.Vault.CryptPadSandboxOrigin)
	}

	// Valid loopback HTTP origins in development.
	t.Setenv("KY_ENV", "development")
	t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", "http://localhost:18951")
	t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", "http://127.0.0.1:18952")
	cfg, err = config.LoadFromEnv()
	if err != nil || cfg.Vault.CryptPadOrigin != "http://localhost:18951" || cfg.Vault.CryptPadSandboxOrigin != "http://127.0.0.1:18952" {
		t.Fatalf("dev loopback cryptpad: cfg=%v err=%v", cfg, err)
	}

	// Rejected configurations: partial, duplicate, same as KY_APP_URL, wildcards, CSP injection,
	// non-HTTPS in production, paths/queries/userinfo/fragments/invalid ports.
	badCases := []struct {
		name, env, main, sandbox, wantErr string
	}{
		{"only main", "production", "https://pad.example.test", "", "must both be set"},
		{"only sandbox", "production", "", "https://sandbox.example.test", "must both be set"},
		{"duplicate", "production", "https://pad.example.test:443/", "https://PAD.EXAMPLE.TEST", "must be distinct"},
		{"main equals app", "production", "https://drive.example.test", "https://sandbox.example.test", "KY_APP_URL"},
		{"sandbox equals app", "production", "https://pad.example.test", "https://drive.example.test:443", "KY_APP_URL"},
		{"wildcard main", "production", "https://*.example.test", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"wildcard sandbox", "production", "https://pad.example.test", "https://*.sandbox.example.test", "KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN"},
		{"csp semicolon injection", "production", "https://pad.example.test;script-src", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"csp space injection", "production", "https://pad.example.test https://evil.test", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"path in origin", "production", "https://pad.example.test/edit", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"query in origin", "production", "https://pad.example.test?a=1", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"fragment in origin", "production", "https://pad.example.test#x", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"userinfo in origin", "production", "https://user@pad.example.test", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"http in prod", "production", "http://localhost:18951", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"http remote in dev", "development", "http://pad.example.test", "http://127.0.0.1:18952", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"javascript scheme", "production", "javascript:alert(1)", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"empty port", "production", "https://pad.example.test:", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"bad port", "production", "https://pad.example.test:70000", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
		{"trailing dot", "production", "https://pad.example.test.", "https://sandbox.example.test", "KYDRIVE_CRYPTPAD_ORIGIN"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KY_ENV", tc.env)
			t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", tc.main)
			t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", tc.sandbox)
			got, err := config.LoadFromEnv()
			if err == nil || got != nil {
				t.Fatalf("accepted (%q, %q) as %+v", tc.main, tc.sandbox, got)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
