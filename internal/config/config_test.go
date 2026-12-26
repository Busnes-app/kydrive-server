package config_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
)

func TestConfigLoadDefaults(t *testing.T) {
	config.SingleTenantOnly(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port 8080, got %d", cfg.Server.Port)
	}
	if cfg.Database.Driver != "sqlite" {
		t.Errorf("expected default driver sqlite, got %s", cfg.Database.Driver)
	}
	if cfg.Captcha.Provider != "pow" {
		t.Errorf("expected default captcha provider pow, got %s", cfg.Captcha.Provider)
	}
	if cfg.Backup.Dir != "" {
		t.Errorf("expected empty default backup dir (sealed local copies off), got %q", cfg.Backup.Dir)
	}
}

func TestConfigLoadFromEnvOverrides(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_PORT", "9090")
	t.Setenv("KY_DB_DRIVER", "postgres")
	t.Setenv("KY_DB_DSN", "postgres://user:pass@localhost:5432/testdb")
	t.Setenv("KY_APP_NAME", "CustomBusnesApp")
	t.Setenv("KY_CAPTCHA_PROVIDER", "turnstile")

	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Server.Port != 9090 {
		t.Errorf("expected port 9090, got %d", cfg.Server.Port)
	}
	if cfg.Database.Driver != "postgres" {
		t.Errorf("expected driver postgres, got %s", cfg.Database.Driver)
	}
	if cfg.Database.DSN != "postgres://user:pass@localhost:5432/testdb" {
		t.Errorf("expected custom DSN, got %s", cfg.Database.DSN)
	}
	if cfg.Server.AppName != "CustomBusnesApp" {
		t.Errorf("expected custom app name, got %s", cfg.Server.AppName)
	}
	if cfg.Captcha.Provider != "turnstile" {
		t.Errorf("expected captcha provider turnstile, got %s", cfg.Captcha.Provider)
	}
}

func TestEncryptionKeyPersistsAcrossLoads(t *testing.T) {
	config.SingleTenantOnly(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_ENCRYPTION_KEY", "")
	a, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Security.EncryptionKey) != 32 || !bytes.Equal(a.Security.EncryptionKey, b.Security.EncryptionKey) {
		t.Fatal("encryption key was not persisted between loads")
	}
	if !a.Security.KeyInDataDir {
		t.Fatal("keyfile in the data directory not reported")
	}
	t.Setenv("KY_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	if c, err := config.LoadFromEnv(); err != nil || !c.Security.KeyInDataDir {
		t.Fatalf("leftover keyfile not reported with an environment key: %v", err)
	}
	if err = os.Remove(filepath.Join(os.Getenv("KY_DATA_DIR"), "encryption.key")); err != nil {
		t.Fatal(err)
	}
	if c, err := config.LoadFromEnv(); err != nil || c.Security.KeyInDataDir {
		t.Fatalf("environment key reported as in the data directory: %v", err)
	}
	// An interrupted drill leaves an opened capsule, deployment key included, under drill/.
	residue := filepath.Join(os.Getenv("KY_DATA_DIR"), "drill", "drill-interrupted")
	if err = os.MkdirAll(residue, 0o700); err != nil {
		t.Fatal(err)
	}
	if c, err := config.LoadFromEnv(); err != nil || !c.Security.KeyInDataDir {
		t.Fatalf("drill residue not reported: %v", err)
	}
	if err = os.RemoveAll(residue); err != nil {
		t.Fatal(err)
	}
	if c, err := config.LoadFromEnv(); err != nil || c.Security.KeyInDataDir {
		t.Fatalf("empty drill directory reported: %v", err)
	}
}

func TestEncryptionKeyFromEnvMustBe32Bytes(t *testing.T) {
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_ENCRYPTION_KEY", "deadbeef")
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("8-byte key accepted")
	}
}

func TestDepositIntervalFromEnv(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"", 24 * time.Hour, true},
		{"90m", 90 * time.Minute, true},
		{"15m", 15 * time.Minute, true},
		{"0", 0, true},
		{"1s", 0, false},
		{"14m", 0, false},
		{"-1h", 0, false},
		{"daily", 0, false},
	} {
		t.Setenv("KY_BACKUP_DEPOSIT_INTERVAL", tc.in)
		cfg, err := config.LoadFromEnv()
		if (err == nil) != tc.ok {
			t.Errorf("%q: err=%v, want ok=%v", tc.in, err, tc.ok)
			continue
		}
		if tc.ok && cfg.Backup.DepositInterval != tc.want {
			t.Errorf("%q: got %v, want %v", tc.in, cfg.Backup.DepositInterval, tc.want)
		}
	}
}

func TestBackupConfigFromEnv(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_BACKUP_DIR", "/tmp/x")
	t.Setenv("KY_BACKUP_KEEP", "3")
	t.Setenv("KY_BACKUP_ALLOW_PRIVATE_RECOVERY", "true")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.Dir != "/tmp/x" || cfg.Backup.Keep != 3 || !cfg.Backup.AllowPrivateRecovery {
		t.Fatalf("%+v", cfg.Backup)
	}
}

func TestBackupKeepBelowOneIsRefused(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_BACKUP_KEEP", "0")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_BACKUP_KEEP") {
		t.Fatalf("want KY_BACKUP_KEEP error, got %v", err)
	}
}

// The operator line is false on a self-hosted install, so only an explicit setting turns it on.
func TestOperatedByBusnesDefaultsOff(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Server.OperatedByBusnes {
		t.Fatalf("default: operated=%v err=%v", cfg != nil && cfg.Server.OperatedByBusnes, err)
	}
	t.Setenv("KY_OPERATED_BY_BUSNES", "true")
	if cfg, err = config.LoadFromEnv(); err != nil || !cfg.Server.OperatedByBusnes {
		t.Fatalf("set: err=%v", err)
	}
	if cfg.Server.AppName != config.DefaultAppName || config.DefaultAppName != "KyDrive" {
		t.Fatalf("capsule identity moved: %q", cfg.Server.AppName)
	}
	t.Setenv("KY_OPERATED_BY_BUSNES", "maybe")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_OPERATED_BY_BUSNES") {
		t.Fatalf("want KY_OPERATED_BY_BUSNES error, got %v", err)
	}
}

func TestUnparseableValuesAreRefusedByName(t *testing.T) {
	config.HostedBase(t)
	for _, tc := range []struct{ key, value string }{
		{"KY_PORT", "80a"},
		{"KY_DB_MAX_OPEN_CONNS", "many"},
		{"KY_CAPTCHA_POW_DIFFICULTY", "1e5"},
		{"KY_BACKUP_KEEP", "seven"},
		{"KY_COOKIE_SECURE", "ture"},
		{"KY_SSO_AUTO_PROVISION", "enabled"},
		{"KY_SCIM_ENABLED", "2"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv("KY_DATA_DIR", t.TempDir())
			t.Setenv(tc.key, tc.value)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("%s=%q: %v", tc.key, tc.value, err)
			}
		})
	}
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_COOKIE_SECURE", "off")
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Security.CookieSecure {
		t.Fatalf("explicit off: %v", err)
	}
}

func TestEnvironmentMustBeKnown(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for _, env := range []string{"prod", "Production", "staging"} {
		t.Setenv("KY_ENV", env)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_ENV") {
			t.Fatalf("KY_ENV=%s: %v", env, err)
		}
	}
}

func TestExamplePlaceholdersRefuseToStart(t *testing.T) {
	config.HostedBase(t)
	for _, key := range []string{"KY_SESSION_SECRET", "KY_KYSIGNON_SECRET", "KY_SCIM_TOKEN", "KY_ADMIN_PASSWORD"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("KY_DATA_DIR", t.TempDir())
			t.Setenv(key, "replace-with-long-random-value")
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s placeholder accepted: %v", key, err)
			}
		})
	}
}

func TestUnreadableDrillDirectoryFailsStartup(t *testing.T) {
	config.HostedBase(t)
	dir := t.TempDir()
	t.Setenv("KY_DATA_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "drill"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "drill") {
		t.Fatalf("unreadable drill directory ignored: %v", err)
	}
}

func TestDrillAndCollectSettings(t *testing.T) {
	config.SingleTenantOnly(t)
	data := t.TempDir()
	t.Setenv("KY_DATA_DIR", data)
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.DrillDir != filepath.Join(data, "drill") || cfg.Backup.DrillTimeout != 2*time.Hour || cfg.Backup.CollectTimeout != 2*time.Hour {
		t.Fatalf("defaults: %+v", cfg.Backup)
	}
	drill := t.TempDir()
	t.Setenv("KY_DRILL_DIR", drill)
	t.Setenv("KY_DRILL_TIMEOUT", "6h")
	t.Setenv("KY_BACKUP_COLLECT_TIMEOUT", "90m")
	if cfg, err = config.LoadFromEnv(); err != nil || cfg.Backup.DrillDir != drill || cfg.Backup.DrillTimeout != 6*time.Hour || cfg.Backup.CollectTimeout != 90*time.Minute || cfg.Security.KeyInDataDir != true {
		t.Fatalf("overrides: %+v %v", cfg, err)
	}
	// Residue of an interrupted drill in KY_DRILL_DIR carries the key too.
	os.Remove(filepath.Join(data, "encryption.key"))
	t.Setenv("KY_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	if cfg, err = config.LoadFromEnv(); err != nil || cfg.Security.KeyInDataDir {
		t.Fatalf("empty drill dir: %v", err)
	}
	if err = os.Mkdir(filepath.Join(drill, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.LoadFromEnv(); err != nil || !cfg.Security.KeyInDataDir {
		t.Fatalf("drill residue in KY_DRILL_DIR not flagged: %v", err)
	}
	for key, value := range map[string]string{"KY_DRILL_DIR": "relative/drill", "KY_DRILL_TIMEOUT": "30s", "KY_BACKUP_COLLECT_TIMEOUT": "soon"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s=%q: %v", key, value, err)
			}
		})
	}
}

// Operator commands on an existing deployment never mint a key or a database.
func TestLoadExistingRefusesAMissingDeployment(t *testing.T) {
	config.SingleTenantOnly(t)
	data := t.TempDir()
	t.Setenv("KY_DATA_DIR", data)
	key := filepath.Join(data, "encryption.key")
	if _, err := config.LoadExisting(); err == nil || !strings.Contains(err.Error(), key) {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := os.Lstat(key); !os.IsNotExist(err) {
		t.Fatal("LoadExisting created a key")
	}
	if _, err := config.LoadFromEnv(); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(data, "ky_server.db")
	if _, err := config.LoadExisting(); err == nil || !strings.Contains(err.Error(), db) {
		t.Fatalf("missing database: %v", err)
	}
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadExisting(); err != nil {
		t.Fatal(err)
	}
}

func TestDriveSizeLimits(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Drive.MaxFileSize != 10<<30 {
		t.Fatalf("defaults: cfg=%+v err=%v", cfg, err)
	}
	t.Setenv("KYDRIVE_MAX_FILE_SIZE", "512MiB")
	if cfg, err = config.LoadFromEnv(); err != nil || cfg.Drive.MaxFileSize != 512<<20 {
		t.Fatalf("overrides: cfg=%+v err=%v", cfg, err)
	}
	for _, bad := range []string{"10", "1023KiB", "2TiB", "ten GiB", "-1GiB", "1.5GiB"} {
		t.Setenv("KYDRIVE_MAX_FILE_SIZE", bad)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_MAX_FILE_SIZE") {
			t.Errorf("%q: want KYDRIVE_MAX_FILE_SIZE error, got %v", bad, err)
		}
	}
}

func TestCompletionAdmissionLimits(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Drive.CompletionCellLimit != 64 || cfg.Drive.CompletionOrgLimit != 4 || cfg.Drive.CompletionQueueLimit != 32 {
		t.Fatalf("defaults: drive=%+v err=%v", cfg.Drive, err)
	}
	t.Setenv("KYDRIVE_COMPLETION_CELL_LIMIT", "128")
	t.Setenv("KYDRIVE_COMPLETION_ORG_LIMIT", "8")
	t.Setenv("KYDRIVE_COMPLETION_QUEUE_LIMIT", "64")
	cfg, err = config.LoadFromEnv()
	if err != nil || cfg.Drive.CompletionCellLimit != 128 || cfg.Drive.CompletionOrgLimit != 8 || cfg.Drive.CompletionQueueLimit != 64 {
		t.Fatalf("overrides: drive=%+v err=%v", cfg.Drive, err)
	}
	for _, tc := range []struct{ key, val string }{
		{"KYDRIVE_COMPLETION_CELL_LIMIT", "0"},
		{"KYDRIVE_COMPLETION_CELL_LIMIT", "10001"},
		{"KYDRIVE_COMPLETION_CELL_LIMIT", "abc"},
		{"KYDRIVE_COMPLETION_ORG_LIMIT", "0"},
		{"KYDRIVE_COMPLETION_ORG_LIMIT", "1001"},
		{"KYDRIVE_COMPLETION_QUEUE_LIMIT", "-1"},
		{"KYDRIVE_COMPLETION_QUEUE_LIMIT", "10001"},
	} {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			t.Setenv(tc.key, tc.val)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("got %v, want error naming %s", err, tc.key)
			}
		})
	}
}

func TestRateLimitExemptNetworksAreValidatedAtStartup(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Security.RateLimitExemptNetworks != "" {
		t.Fatalf("default: cfg=%+v err=%v", cfg, err)
	}
	t.Setenv("KY_RATE_LIMIT_EXEMPT_NETWORKS", " 203.0.113.9/24, 2001:db8:1::/48 ")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Security.RateLimitExemptNetworks; got != "203.0.113.0/24,2001:db8:1::/48" {
		t.Fatalf("RateLimitExemptNetworks = %q", got)
	}
	for _, bad := range []string{"0.0.0.0/0", "10.0.0.0/8", "::/0", "2001:db8::/32", "127.0.0.1", "office"} {
		t.Setenv("KY_RATE_LIMIT_EXEMPT_NETWORKS", bad)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_RATE_LIMIT_EXEMPT_NETWORKS") {
			t.Errorf("%q: err = %v, want a startup failure naming the variable", bad, err)
		}
	}
}

// Audit records are kept for good unless a period of at least an hour is set.
func TestAuditRetentionIsOffOrAtLeastAnHour(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for v, want := range map[string]time.Duration{"": 0, "0": 0, "1h": time.Hour, "24h": 24 * time.Hour} {
		t.Setenv("KYDRIVE_AUDIT_RETENTION", v)
		if cfg, err := config.LoadFromEnv(); err != nil || cfg.Drive.AuditRetention != want {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, bad := range []string{"59m", "-24h", "24", "a day"} {
		t.Setenv("KYDRIVE_AUDIT_RETENTION", bad)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_AUDIT_RETENTION") {
			t.Errorf("%q: err = %v, want a startup failure naming the variable", bad, err)
		}
	}
}

// The sign-on start budget defaults to an office behind one address and must be positive; only a
// changed value enters the replica fingerprint, so existing records keep theirs.
func TestSSOStartPerMinute(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Security.SSOStartPerMinute != config.DefaultSSOStartPerMinute {
		t.Fatalf("default: %v %v", cfg, err)
	}
	if _, ok := config.ReplicaFingerprint(cfg)["KY_RATE_LIMIT_SSO_START_PER_MINUTE"]; ok {
		t.Fatal("the default entered the replica fingerprint")
	}
	t.Setenv("KY_RATE_LIMIT_SSO_START_PER_MINUTE", "500")
	if cfg, err = config.LoadFromEnv(); err != nil || cfg.Security.SSOStartPerMinute != 500 {
		t.Fatalf("set: %v %v", cfg, err)
	}
	if _, ok := config.ReplicaFingerprint(cfg)["KY_RATE_LIMIT_SSO_START_PER_MINUTE"]; !ok {
		t.Fatal("a changed value is missing from the replica fingerprint")
	}
	for _, bad := range []string{"0", "-1", "many"} {
		t.Setenv("KY_RATE_LIMIT_SSO_START_PER_MINUTE", bad)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_RATE_LIMIT_SSO_START_PER_MINUTE") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

// Multi-tenant mode is refused until it is built; anything else but single is a typo.
func TestTenancyMode(t *testing.T) {
	config.SingleTenantOnly(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	for _, ok := range []string{"", "single"} {
		t.Setenv("KYDRIVE_TENANCY", ok)
		if _, err := config.LoadFromEnv(); err != nil {
			t.Fatalf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"multi", "Single", "saas"} {
		t.Setenv("KYDRIVE_TENANCY", bad)
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_TENANCY") {
			t.Errorf("%q: want KYDRIVE_TENANCY error, got %v", bad, err)
		}
	}
}

func TestPeopleFoldersNeedMultiTenancy(t *testing.T) {
	config.SingleTenantOnly(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Database.PeopleFolders {
		t.Fatalf("not off by default: %v", err)
	}
	t.Setenv("KYDRIVE_PEOPLE_FOLDERS", "true")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_PEOPLE_FOLDERS") {
		t.Fatalf("got %v", err)
	}
}

func TestSessionSecretFile(t *testing.T) {
	config.HostedBase(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_SESSION_SECRET", "")
	secret := strings.Repeat("s", 40)
	file := filepath.Join(t.TempDir(), "session_secret")
	if err := os.WriteFile(file, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KY_SESSION_SECRET_FILE", file)
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Security.SessionSecret != secret {
		t.Fatalf("file secret not used: %v", err)
	}
	t.Setenv("KY_SESSION_SECRET", strings.Repeat("t", 40))
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("conflicting KY_SESSION_SECRET accepted")
	}
	t.Setenv("KY_SESSION_SECRET", "")
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_SESSION_SECRET_FILE") {
		t.Fatalf("world-readable secret file accepted: %v", err)
	}
}
