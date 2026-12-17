package config_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

func restoreKey(t *testing.T) string {
	t.Helper()
	k, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k.Public().Bytes())
}

// TestVaultRestoreTrust: the deployment ID and at most two operator restore keys are set
// together, need the vault keys and differ from them; the restart report URL is https and its
// token file needs it.
func TestVaultRestoreTrust(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KYDRIVE_VAULT_DEPLOYMENT", "krotri-staging")
	t.Setenv("KYDRIVE_VAULT_RESTORE_KEYS", restoreKey(t))
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "require vault publisher and witness keys") {
		t.Fatalf("restore keys without vault keys: %v", err)
	}
	vaultKeys(t)
	a, b := restoreKey(t), restoreKey(t)
	t.Setenv("KYDRIVE_VAULT_RESTORE_KEYS", a+","+b)
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Vault.Deployment != "krotri-staging" || len(cfg.Vault.NoticeTrust().Keys) != 2 {
		t.Fatalf("two keys: %v %v", cfg, err)
	}
	for name, env := range map[string]map[string]string{
		"three keys":      {"KYDRIVE_VAULT_RESTORE_KEYS": a + "," + b + "," + restoreKey(t)},
		"bad key":         {"KYDRIVE_VAULT_RESTORE_KEYS": "eA=="},
		"no deployment":   {"KYDRIVE_VAULT_DEPLOYMENT": ""},
		"bad deployment":  {"KYDRIVE_VAULT_DEPLOYMENT": "krotri staging"},
		"no keys":         {"KYDRIVE_VAULT_RESTORE_KEYS": ""},
		"witness key":     {"KYDRIVE_VAULT_RESTORE_KEYS": os.Getenv("KYDRIVE_VAULT_WITNESS_KEY")},
		"http report":     {"KYDRIVE_VAULT_RESTART_REPORT_URL": "http://events.example.test/v1"},
		"report userinfo": {"KYDRIVE_VAULT_RESTART_REPORT_URL": "https://u:p@events.example.test/v1"},
		"token, no url":   {"KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE": "/nonexistent"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.LoadFromEnv(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("report-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KYDRIVE_VAULT_RESTART_REPORT_URL", "https://events.example.test/v1/kydrive")
	t.Setenv("KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE", token)
	if cfg, err = config.LoadFromEnv(); err != nil || cfg.Vault.RestartReportURL != "https://events.example.test/v1/kydrive" || cfg.Vault.RestartReportToken != "report-token" {
		t.Fatalf("report target: %+v %v", cfg.Vault, err)
	}
}
