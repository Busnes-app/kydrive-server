package config_test

import (
	"bytes"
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
	config.HostedWitness(t)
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
		if config.HostedBuild() && strings.HasPrefix(c.raw, "http://") {
			c.want = "" // the hosted build pins its witness, and a pin needs https
		}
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

// TestVaultSeenWitness: the seen-heads witness is a key and an HTTPS origin set together, with
// the web vault's witness, and is neither the feed witness's key nor its host.
func TestVaultSeenWitness(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	vaultKeys(t)
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
	other, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(other.Public().Bytes())
	for _, c := range []struct{ key, url, want string }{
		{key, "https://Seen.Example.test:443", "https://seen.example.test"},
		{key, "", ""},
		{"", "https://seen.example.test", ""},
		{key, "http://seen.example.test", ""},
		{key, "https://witness.example.test", ""},
		{os.Getenv("KYDRIVE_VAULT_WITNESS_KEY"), "https://seen.example.test", ""},
		{"not-a-key", "https://seen.example.test", ""},
	} {
		t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_KEY", c.key)
		t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_URL", c.url)
		cfg, err := config.LoadFromEnv()
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%q %q accepted", c.key, c.url)
		case c.want != "" && (err != nil || cfg.Vault.SeenWitnessURL != c.want || cfg.Vault.SeenWitness == nil):
			t.Errorf("%q: %v", c.url, err)
		}
	}
	t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_KEY", "")
	t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_URL", "")
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Vault.SeenWitness != nil || cfg.Vault.SeenWitnessURL != "" {
		t.Fatalf("unset: %v", err)
	}
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "")
	t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_KEY", key)
	t.Setenv("KYDRIVE_VAULT_SEEN_WITNESS_URL", "https://seen.example.test")
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("a seen-heads witness without the web vault's witness")
	}
}

// TestVaultWitnessPins: KYDRIVE_VAULT_WITNESS_PINS lists base64 SHA-256 SPKI digests and needs
// a witness URL.
func TestVaultWitnessPins(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_SESSION_SECRET", strings.Repeat("s", 32))
	t.Setenv("KY_SCIM_ENABLED", "false")
	vaultKeys(t)
	pin := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "")
	t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", pin(1))
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "requires KYDRIVE_VAULT_WITNESS_URL") {
		t.Fatalf("pins without a witness URL: %v", err)
	}
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
	for _, raw := range []string{"nope", base64.StdEncoding.EncodeToString([]byte("short")), pin(1) + ",x"} {
		t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", raw)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_VAULT_WITNESS_PINS") {
			t.Errorf("%q: %v", raw, err)
		}
	}
	// Pins need https in every build: a loopback HTTP witness never runs the TLS pin check.
	t.Setenv("KY_ENV", "development")
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "http://localhost:18970")
	t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", pin(1))
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "requires an https KYDRIVE_VAULT_WITNESS_URL") {
		t.Fatalf("pins with a loopback HTTP witness: %v", err)
	}
	t.Setenv("KY_ENV", "production")
	t.Setenv("KYDRIVE_VAULT_WITNESS_URL", "https://witness.example.test")
	t.Setenv("KYDRIVE_VAULT_WITNESS_PINS", pin(1)+", "+pin(2))
	cfg, err := config.LoadFromEnv()
	if err != nil || len(cfg.Vault.WitnessPins) != 2 || cfg.Vault.WitnessPins[1][0] != 2 {
		t.Fatalf("two pins: %v %v", cfg, err)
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

// TestCryptPadOriginsHostCanonicalization verifies that origin hosts are canonicalized to their
// browser ASCII form before distinct-origin checks and CSP emission, and that legacy numeric IPv4
// spellings and malformed hosts are refused.
func TestCryptPadOriginsHostCanonicalization(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_APP_URL", "https://drive.example.test")
	t.Setenv("KY_SESSION_SECRET", strings.Repeat("s", 32))
	t.Setenv("KY_SCIM_ENABLED", "false")
	vaultKeys(t)

	// Valid non-canonical origins canonicalize to compressed lowercase IPv6, dotted-quad IPv4,
	// and IDNA Lookup ASCII, and round-trip idempotently through ValidOrigin.
	validCases := []struct {
		name, env, main, sandbox, wantMain, wantSandbox string
	}{
		{
			"expanded ipv6 and unicode idn", "production",
			"https://[2001:0db8:0000:0000:0000:0000:0000:0001]:443/", "https://Bücher.Example.Test",
			"https://[2001:db8::1]", "https://xn--bcher-kva.example.test",
		},
		{
			"expanded ipv6 with non-default port", "production",
			"https://[2001:0DB8::1]:8443", "https://[2001:0db8::2]:8443",
			"https://[2001:db8::1]:8443", "https://[2001:db8::2]:8443",
		},
		{
			"expanded loopback ipv6 in dev", "development",
			"http://[0:0:0:0:0:0:0:1]:18951", "http://LOCALHOST:18952",
			"http://[::1]:18951", "http://localhost:18952",
		},
		{
			"dotted-quad ipv4 origins", "production",
			"https://192.0.2.1", "https://192.0.2.2",
			"https://192.0.2.1", "https://192.0.2.2",
		},
		{
			"numeric-looking dns subdomains", "production",
			"https://0x1.example.test", "https://127.example.test",
			"https://0x1.example.test", "https://127.example.test",
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Setenv("KY_ENV", tc.env)
			t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", tc.main)
			t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", tc.sandbox)
			cfg, err := config.LoadFromEnv()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Vault.CryptPadOrigin != tc.wantMain || cfg.Vault.CryptPadSandboxOrigin != tc.wantSandbox {
				t.Fatalf("got (%q, %q), want (%q, %q)", cfg.Vault.CryptPadOrigin, cfg.Vault.CryptPadSandboxOrigin, tc.wantMain, tc.wantSandbox)
			}
			dev := tc.env == "development"
			for _, canon := range []string{cfg.Vault.CryptPadOrigin, cfg.Vault.CryptPadSandboxOrigin} {
				again, err := config.ValidOrigin(canon, dev)
				if err != nil || again != canon {
					t.Fatalf("ValidOrigin(%q) = (%q, %v), want idempotent", canon, again, err)
				}
			}
		})
	}

	// Browser-equivalent main/sandbox pairs must be rejected as not distinct.
	equivalentPairs := []struct {
		name, env, main, sandbox string
	}{
		{"expanded vs compressed ipv6", "production", "https://[2001:0db8:0000:0000:0000:0000:0000:0001]", "https://[2001:db8::1]"},
		{"uppercase vs lowercase ipv6", "production", "https://[2001:DB8::1]", "https://[2001:db8::1]"},
		{"expanded vs compressed ipv6 with default port", "production", "https://[2001:0db8::1]:443/", "https://[2001:db8::1]"},
		{"expanded vs compressed loopback ipv6 dev", "development", "http://[0:0:0:0:0:0:0:1]:18951", "http://[::1]:18951"},
		{"ipv4-mapped ipv6 dotted vs hex", "production", "https://[::ffff:127.0.0.1]", "https://[::ffff:7f00:1]"},
		{"unicode idn vs punycode", "production", "https://bücher.example.test", "https://xn--bcher-kva.example.test"},
		{"uppercase unicode idn vs punycode", "production", "https://BÜCHER.EXAMPLE.TEST", "https://xn--bcher-kva.example.test"},
		{"uppercase punycode vs unicode idn", "production", "https://XN--BCHER-KVA.EXAMPLE.TEST", "https://bücher.example.test"},
		{"nfd vs nfc unicode idn", "production", "https://bu\u0308cher.example.test", "https://bücher.example.test"},
		{"ideographic dot vs ascii dot", "production", "https://pad。example.test", "https://pad.example.test"},
		{"fullwidth ipv4 vs ascii ipv4", "production", "https://１２７.０.０.１", "https://127.0.0.1"},
	}
	for _, tc := range equivalentPairs {
		t.Run("distinct/"+tc.name, func(t *testing.T) {
			t.Setenv("KY_ENV", tc.env)
			t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", tc.main)
			t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", tc.sandbox)
			got, err := config.LoadFromEnv()
			if err == nil || got != nil {
				t.Fatalf("accepted equivalent pair (%q, %q) as %+v", tc.main, tc.sandbox, got)
			}
			if !strings.Contains(err.Error(), "must be distinct") {
				t.Fatalf("err = %q, want substring %q", err.Error(), "must be distinct")
			}
		})
	}

	// Browser-equivalent KY_APP_URL spellings must also be rejected.
	appURLCases := []struct {
		name, appURL, main, sandbox, wantErr string
	}{
		{"unicode app url vs punycode main", "https://bücher.example.test", "https://xn--bcher-kva.example.test", "https://sandbox.example.test", "KY_APP_URL"},
		{"expanded ipv6 app url vs compressed sandbox", "https://[2001:0db8:0000::1]", "https://pad.example.test", "https://[2001:db8::1]", "KY_APP_URL"},
		{"legacy ipv4 app url fails closed", "https://127.1", "https://127.0.0.1", "https://sandbox.example.test", "KY_APP_URL"},
	}
	for _, tc := range appURLCases {
		t.Run("appurl/"+tc.name, func(t *testing.T) {
			t.Setenv("KY_ENV", "production")
			t.Setenv("KY_APP_URL", tc.appURL)
			t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", tc.main)
			t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", tc.sandbox)
			got, err := config.LoadFromEnv()
			if err == nil || got != nil {
				t.Fatalf("accepted (%q, %q) with KY_APP_URL=%q as %+v", tc.main, tc.sandbox, tc.appURL, got)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Legacy IPv4 forms (shorthand, decimal, octal, hex), invalid numeric hosts, zone IDs,
	// malformed punycode, trailing Unicode dots and Unicode spaces must be refused outright.
	refusedHosts := []struct {
		name, main, sandbox string
	}{
		{"shorthand ipv4 vs dotted quad", "https://127.1", "https://127.0.0.1"},
		{"shorthand ipv4 alone", "https://127.1", "https://sandbox.example.test"},
		{"three-part ipv4", "https://127.0.1", "https://127.0.0.1"},
		{"decimal integer ipv4", "https://2130706433", "https://127.0.0.1"},
		{"octal ipv4", "https://0177.0.0.1", "https://127.0.0.1"},
		{"octal last octet ipv4", "https://127.0.0.01", "https://127.0.0.1"},
		{"hex integer ipv4", "https://0x7f000001", "https://127.0.0.1"},
		{"mixed hex ipv4", "https://0x7f.0.0.1", "https://127.0.0.1"},
		{"hex last octet ipv4", "https://127.0.0.0x1", "https://127.0.0.1"},
		{"bare 0x ipv4", "https://0x", "https://sandbox.example.test"},
		{"fullwidth shorthand ipv4", "https://１２７。１", "https://127.0.0.1"},
		{"out-of-range numeric host", "https://999.999.999.999", "https://sandbox.example.test"},
		{"invalid octal ipv4", "https://08.0.0.1", "https://sandbox.example.test"},
		{"numeric tld", "https://foo.123", "https://sandbox.example.test"},
		{"ipv6 zone id", "https://[fe80::1%25eth0]", "https://sandbox.example.test"},
		{"invalid punycode", "https://xn--invalid---.example.test", "https://sandbox.example.test"},
		{"trailing ideographic dot", "https://bücher.example.test。", "https://sandbox.example.test"},
		{"unicode nbsp in host", "https://pad\u00a0.example.test", "https://sandbox.example.test"},
	}
	for _, tc := range refusedHosts {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			t.Setenv("KY_ENV", "production")
			t.Setenv("KY_APP_URL", "https://drive.example.test")
			t.Setenv("KYDRIVE_CRYPTPAD_ORIGIN", tc.main)
			t.Setenv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", tc.sandbox)
			got, err := config.LoadFromEnv()
			if err == nil || got != nil {
				t.Fatalf("accepted refused host (%q, %q) as %+v", tc.main, tc.sandbox, got)
			}
			if !strings.Contains(err.Error(), "KYDRIVE_CRYPTPAD_ORIGIN") {
				t.Fatalf("err = %q, want substring %q", err.Error(), "KYDRIVE_CRYPTPAD_ORIGIN")
			}
		})
	}
}
