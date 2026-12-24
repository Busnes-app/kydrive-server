//go:build kyhosted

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

func gateRefusalWant() string { return "this is a hosted build: the issuer must be" }

const hostedIssuerRefusal = "this is a hosted build: the issuer must be https://id.krotri.app or https://id.staging.krotri.app"

func TestHostedBuildGate(t *testing.T) {
	if !multiTenantBuild || !hostedBuild || vaultBrowserBuild {
		t.Fatalf("multiTenantBuild=%v hostedBuild=%v vaultBrowserBuild=%v, want true true false",
			multiTenantBuild, hostedBuild, vaultBrowserBuild)
	}
}

// The hosted build serves exactly the compiled-in issuer hosts, nothing near them.
func TestHostedBuildIssuer(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"https://id.krotri.app":             true,
		"https://id.krotri.app/":            true,
		"https://ID.Krotri.APP":             true,
		"https://id.staging.krotri.app":     true,
		"":                                  false,
		"https://id.e2e.test":               false,
		"https://krotri.app":                false,
		"https://evil.id.krotri.app":        false,
		"https://id.krotri.app.example.com": false,
		"https://id.krotri.app:8443":        false,
		"https://id.krotri.app:443":         false,
		"https://id.krotri.app:":            false,
		"http://id.krotri.app":              false,
		"https://user@id.krotri.app":        false,
		"https://id.krotri.app/realm":       false,
		"https://id.krotri.app?x=1":         false,
		"https://id.krotri.app?":            false,
		"https://id.krotri.app#x":           false,
		"://bad":                            false,
	} {
		t.Run(issuer, func(t *testing.T) {
			setMultiEnv(t, issuer)
			cfg, err := LoadFromEnv()
			if ok && (err != nil || cfg.Database.Tenancy != "multi" || cfg.SSO.KySignOnIssuer != issuer) {
				t.Fatalf("got %v, want a multi-tenant configuration", err)
			}
			if !ok && (err == nil || cfg != nil || !strings.Contains(err.Error(), hostedIssuerRefusal)) {
				t.Fatalf("got cfg=%v err=%v, want the hosted issuer refusal", cfg != nil, err)
			}
		})
	}
}

// The suite moved from Zentri to Krotri (2 Dec 2026): the old issuer hosts are refused.
func TestHostedBuildRefusesZentri(t *testing.T) {
	for _, issuer := range []string{"https://id.zentri.me", "https://id.zentri.me/", "https://id.staging.zentri.me"} {
		t.Run(issuer, func(t *testing.T) {
			setMultiEnv(t, issuer)
			if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), hostedIssuerRefusal) {
				t.Fatalf("got %v, want the hosted issuer refusal", err)
			}
		})
	}
}

// The hosted build has no single-tenant mode: unset, empty, single or anything else stops it,
// for the server and every command, before anything else is read or created.
func TestHostedBuildMode(t *testing.T) {
	const want = "this is a hosted build: KYDRIVE_TENANCY=multi is required"
	for _, mode := range []string{"unset", "", "single", "Multi", "multi "} {
		t.Run(mode, func(t *testing.T) {
			setMultiEnv(t, "https://id.krotri.app")
			data := filepath.Join(t.TempDir(), "data")
			t.Setenv("KY_DATA_DIR", data)
			t.Setenv("KYDRIVE_TENANCY", mode)
			if mode == "unset" {
				os.Unsetenv("KYDRIVE_TENANCY") // restored by the Setenv above
			}
			for name, load := range map[string]func() (*Config, error){"LoadFromEnv": LoadFromEnv, "LoadExisting": LoadExisting} {
				if cfg, err := load(); err == nil || cfg != nil || err.Error() != want {
					t.Errorf("%s: got %v, want %q", name, err, want)
				}
			}
			if _, err := os.Stat(data); !os.IsNotExist(err) {
				t.Error("refused hosted startup created the data directory")
			}
			for _, args := range [][]string{nil, {"version"}, {"storage-seq"}} {
				if err := HostedCommand(args); err == nil || err.Error() != want {
					t.Errorf("%v: got %v, want %q", args, err, want)
				}
			}
		})
	}
}

// In multi mode the hosted build runs the server, the probe and the multi-tenant maintenance
// and restore commands; every command for a single-tenant install, its local accounts, its
// directory or its capsules is refused.
func TestHostedBuildCommands(t *testing.T) {
	setMultiEnv(t, "https://id.krotri.app")
	for _, args := range [][]string{nil, {"healthcheck"}, {"version"}, {"accept-replica-config"}, {"storage-seq", "-h"}, {"missing-files"},
		{"restore"}, {"restore-reset"}} {
		if err := HostedCommand(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	// Hosted bulk restore is off by default, and on only when explicitly enabled.
	if err := HostedCommand([]string{"bulk-restore"}); err == nil || !strings.Contains(err.Error(), "off in this hosted build") {
		t.Errorf("bulk-restore ran by default: %v", err)
	}
	t.Setenv("KYDRIVE_HOSTED_BULK_RESTORE", "on")
	if err := HostedCommand([]string{"bulk-restore"}); err != nil {
		t.Errorf("bulk-restore enabled: %v", err)
	}
	for _, cmd := range []string{"apply-setup", "init-admin", "rename-local-admin", "set-directory-role", "bulk-init",
		"backup-drill", "export-capsule", "deposit",
		"migrate-postgres", "-addr", "unknown"} {
		if err := HostedCommand([]string{cmd}); err == nil || err.Error() != cmd+": not available in this hosted build" {
			t.Errorf("%s: got %v, want the hosted refusal", cmd, err)
		}
	}
}

// The installer's SSO issuer meets the same rule, should it be reached.
func TestHostedBuildInstallerIssuer(t *testing.T) {
	dir := t.TempDir()
	secret, token := filepath.Join(dir, "client"), filepath.Join(dir, "scim")
	for _, f := range []string{secret, token} {
		if err := os.WriteFile(f, []byte("private-"+filepath.Base(f)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, issuer := range []string{"https://id.e2e.test", "https://id.krotri.app:8443", "https://id.zentri.me"} {
		b := applysetup.Common{
			Schema:  applysetup.Schema,
			Service: "kydrive",
			SetupID: "271333e2-c221-4601-b249-563b3d828530",
			SSO: &applysetup.SSO{
				IssuerURL:        issuer,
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
		if err := ApplyInstallerConfiguration(cfg, b); err == nil || !strings.Contains(err.Error(), hostedIssuerRefusal) {
			t.Errorf("%s: got %v, want the hosted issuer refusal", issuer, err)
		}
	}
}

// The hosted build with vault keys refuses to start without a pinned witness (rollback spec
// §6.1), in any KY_ENV: the URL alone, or neither, is refused; the URL with pins starts.
func TestHostedVaultRequiresWitnessPins(t *testing.T) {
	setMultiEnv(t, "https://id.krotri.app")
	t.Setenv("KY_DATA_DIR", t.TempDir())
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
	// KY_ENV never lifts it: development, the default, is refused the same way (council #314 r3).
	for _, env := range []string{"production", "development", ""} {
		t.Setenv("KY_ENV", env)
		for _, url := range []string{"", "https://witness.example.test"} {
			t.Setenv("KYDRIVE_VAULT_WITNESS_URL", url)
			if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "requires an https KYDRIVE_VAULT_WITNESS_URL and KYDRIVE_VAULT_WITNESS_PINS") {
				t.Fatalf("KY_ENV=%q, witness URL %q without pins: %v", env, url, err)
			}
		}
	}
	// Valid pins never admit a plain HTTP witness, which would skip the TLS pin check: not even
	// development's loopback HTTP (council #314 r3, Security).
	t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	for _, env := range []string{"development", ""} {
		t.Setenv("KY_ENV", env)
		for _, url := range []string{"http://localhost:18970", "http://127.0.0.1:18970"} {
			t.Setenv("KYDRIVE_VAULT_WITNESS_URL", url)
			if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "requires an https KYDRIVE_VAULT_WITNESS_URL") {
				t.Fatalf("KY_ENV=%q, pinned witness %q: %v", env, url, err)
			}
		}
	}
	t.Setenv("KY_ENV", "production")
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
	if cfg, err := LoadFromEnv(); err != nil || len(cfg.Vault.WitnessPins) != 1 {
		t.Fatalf("pinned witness: %v", err)
	}
}
