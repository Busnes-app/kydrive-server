package config

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/keyfile"
	"github.com/Busnes-app/ky-primitives/netallow"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"golang.org/x/net/idna"
)

// Config encapsulates all runtime configuration for kydrive-server.
type Config struct {
	Server        ServerConfig        `json:"server"`
	Database      DatabaseConfig      `json:"database"`
	Security      SecurityConfig      `json:"security"`
	SSO           SSOConfig           `json:"sso"`
	SCIM          SCIMConfig          `json:"scim"`
	Backup        BackupConfig        `json:"backup"`
	Captcha       CaptchaConfig       `json:"captcha"`
	ObjectStorage ObjectStorageConfig `json:"object_storage"`
	Drive         DriveConfig         `json:"drive"`
	Vault         VaultConfig         `json:"-"`
}

// VaultConfig enables the vault control plane when both keys are set.
type VaultConfig struct {
	Publisher     *hybridsig.PrivateKey
	Witness       *hybridsig.PublicKey
	BrowserOrigin string
	// WitnessURL (KYDRIVE_VAULT_WITNESS_URL) is the witness's origin, which the web vault's
	// relay (/api/vault-witness) forwards to. Empty leaves the web vault off.
	WitnessURL string
	// SeenWitness (KYDRIVE_VAULT_SEEN_WITNESS_KEY, std base64) and SeenWitnessURL
	// (KYDRIVE_VAULT_SEEN_WITNESS_URL) are the seen-heads witness, the second vault-witness
	// instance that checks KyIdentity's cross-device record (rollback protection spec §4.2,
	// §6.1), and its origin, which /api/vault-seen-witness relays to. Both or neither; while
	// set, a web device publishes every head before showing it and keeps a vault closed when it
	// cannot. Unset, the web vault keeps the feed's own floors only.
	SeenWitness    *hybridsig.PublicKey
	SeenWitnessURL string
	// WitnessPins (KYDRIVE_VAULT_WITNESS_PINS, comma separated std base64 SHA-256 digests of
	// the witness TLS leaf's SubjectPublicKeyInfo) pin the server's own witness reads (the
	// divergence self-check and the restore notice tool). Empty uses system trust alone.
	WitnessPins [][]byte
	// Gateway (KYDRIVE_VAULT_GATEWAY_KEY, std base64) is the vault gateway's Ed25519 key, the
	// same key the relay lists in adminKeys. It signs the gateway's history reports; without
	// it no edit reaches the relay, as the history it adds could not be charged.
	Gateway ed25519.PublicKey
	// CryptPadOrigin (KYDRIVE_CRYPTPAD_ORIGIN) and CryptPadSandboxOrigin
	// (KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN) are the two distinct HTTPS origins of the configured
	// CryptPad editor (loopback HTTP in development). Both must be set together and separate
	// from KY_APP_URL; when set, only these exact origins are admitted to frame-src and
	// connect-src in the app CSP.
	CryptPadOrigin        string
	CryptPadSandboxOrigin string
	// Deployment (KYDRIVE_VAULT_DEPLOYMENT) and RestoreKeys (KYDRIVE_VAULT_RESTORE_KEYS, comma
	// separated std base64 hybridsig public keys, at most two for rotation) are the operator
	// restore notice trust: the deployment ID every notice must name, and the offline keys that
	// sign notices. Both set or both empty; empty accepts no notice, only the discard restart.
	Deployment  string
	RestoreKeys []*hybridsig.PublicKey
	// RestartReportURL (KYDRIVE_VAULT_RESTART_REPORT_URL, https) is the fleet monitor's event
	// log, which receives each accepted feed restart; RestartReportToken
	// (KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE) is its bearer token. Empty keeps reports queued.
	RestartReportURL   string
	RestartReportToken string
	// RestartReportKey (KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE, at least 32 bytes) keys the
	// report's org tag. Unset, RestartReportOrgKey derives it from the deployment key.
	RestartReportKey []byte
}

// NoticeTrust is the restore notice trust from this configuration.
func (v VaultConfig) NoticeTrust() vault.NoticeTrust {
	return vault.NoticeTrust{Deployment: v.Deployment, Keys: v.RestoreKeys}
}

// DriveConfig bounds resumable uploads and completion admission.
type DriveConfig struct {
	MaxFileSize          int64 `json:"max_file_size"`
	CompletionCellLimit  int   `json:"completion_cell_limit,omitempty"`
	CompletionOrgLimit   int   `json:"completion_org_limit,omitempty"`
	CompletionQueueLimit int   `json:"completion_queue_limit,omitempty"`
	// KyPostURL (KYDRIVE_KYPOST_URL, https://host) and KyPostSecret (KYDRIVE_KYPOST_SECRET_FILE,
	// at least 32 bytes) pair KyPost from the environment; empty leaves pairing to KyIdentity.
	KyPostURL    string `json:"kypost_url,omitempty"`
	KyPostSecret []byte `json:"-"`
	// AuditRetention (KYDRIVE_AUDIT_RETENTION) is how long audit records and activity are kept; 0 is for good.
	AuditRetention time.Duration `json:"audit_retention,omitempty"`
}

// ServerConfig defines HTTP and network settings.
type ServerConfig struct {
	Host         string        `json:"host"`
	Port         int           `json:"port"`
	AppURL       string        `json:"app_url"`
	AppName      string        `json:"app_name"`
	ReadTimeout  time.Duration `json:"read_timeout"`
	WriteTimeout time.Duration `json:"write_timeout"`
	Environment  string        `json:"environment"`
	// OperatedByBusnes (KY_OPERATED_BY_BUSNES, default off) shows ky-ui's operator line on
	// sign-in and About; a self-hosted install shows only "Built on Ky Technologies.".
	OperatedByBusnes bool `json:"operated_by_busnes"`
	// AndroidAssetLinks (KY_ANDROID_ASSETLINKS_JSON) is served at /.well-known/assetlinks.json and
	// names the apps a phone may sign in from; "" keeps that sign-in off.
	AndroidAssetLinks string `json:"-"`
}

// DatabaseConfig holds connection settings for pluggable storage (SQLite, PostgreSQL, MySQL).
type DatabaseConfig struct {
	Driver          string        `json:"driver"` // "sqlite", "postgres", "mysql"
	DSN             string        `json:"dsn"`    // Connection string or file path
	DataDir         string        `json:"data_dir"`
	MaxOpenConns    int           `json:"max_open_conns"`
	MaxIdleConns    int           `json:"max_idle_conns"`
	ConnMaxLifetime time.Duration `json:"conn_max_lifetime"`
	// Tenancy is the drive's tenancy mode, single unless set; StaffOrg is a multi-tenant
	// drive's staff org. Configuration offers only single until multi-tenant mode ships.
	Tenancy  string   `json:"-"`
	StaffOrg string   `json:"-"`
	Cells    []string `json:"-"`
	// PeopleFolders (KYDRIVE_PEOPLE_FOLDERS, off) lets people make people folders and add others to
	// them. Multi-tenant only, and only once every replica runs a release that knows them.
	PeopleFolders bool `json:"-"`
}

// SQLitePath is the SQLite database file DSN names.
func (d DatabaseConfig) SQLitePath() string {
	path, _, _ := strings.Cut(strings.TrimPrefix(d.DSN, "file:"), "?")
	return path
}

// DefaultSSOStartPerMinute lets 200 people behind one address each start sign-on within a minute.
const DefaultSSOStartPerMinute = 300

// SecurityConfig holds encryption keys, cookie secrets, and session settings.
type SecurityConfig struct {
	SessionSecret string `json:"session_secret"`
	EncryptionKey []byte `json:"-"` // 32 bytes for AES-256-GCM; never serialised
	CookieSecure  bool   `json:"cookie_secure"`
	CookieDomain  string `json:"cookie_domain"`
	SessionTTL    time.Duration
	// TrustedProxies is the parsed KY_TRUSTED_PROXIES allowlist. Only a request whose peer
	// address falls inside it may speak for a client other than itself.
	TrustedProxies []netip.Prefix `json:"-"`
	// RateLimitExemptNetworks is KY_RATE_LIMIT_EXEMPT_NETWORKS in netallow's canonical form:
	// office networks whose requests skip per-IP limits. The admin setting adds to it.
	RateLimitExemptNetworks string `json:"-"`
	// SSOStartPerMinute is KY_RATE_LIMIT_SSO_START_PER_MINUTE: the per-address budget for starting
	// sign-on (the hosted keyring start and the email routing step). Those only redirect to
	// KyIdentity, which checks credentials, so it is sized for an office behind one NAT address.
	SSOStartPerMinute int `json:"-"`
	// KeyInDataDir is set while <DataDir>/encryption.key exists, whether or not the key was
	// read from it, or while <DataDir>/drill holds residue of an interrupted recovery drill
	// (its opened capsule carries the key): a copy of the data directory then decrypts itself.
	KeyInDataDir bool `json:"-"`
	// IdentityKey signs the TLS pin statement linked devices roll over to (KYDRIVE_IDENTITY_KEY_FILE,
	// default <DataDir>/identity.key). Never rotated: devices hold its public half. nil only for
	// an operator command on a deployment whose server has not yet created it.
	IdentityKey ed25519.PrivateKey `json:"-"`
	// TLSCertFile (KYDRIVE_TLS_CERT_FILE, absolute) is the certificate the reverse proxy serves,
	// PEM, leaf first: the TLS pin statement signs only its key.
	TLSCertFile string `json:"-"`
	// TLSPinProbe (KYDRIVE_TLS_PIN_PROBE, off) signs the leaf a probe of KY_APP_URL reaches when
	// no TLSCertFile is set: for a front with no certificate to mount (Cloudflare Tunnel). Anyone
	// on the server's own path with a trusted certificate for the name gets it signed.
	TLSPinProbe bool `json:"-"`
}

// SSOConfig holds identity provider and federation parameters.
type SSOConfig struct {
	Enabled            bool   `json:"enabled"`
	KySignOnIssuer     string `json:"kysignon_issuer"`
	KySignOnClientID   string `json:"kysignon_client_id"`
	KySignOnSecret     string `json:"kysignon_secret"`
	KySignOnHMACSecret string `json:"kysignon_hmac_secret"`
	GenericOIDCIssuer  string `json:"generic_oidc_issuer"`
	SAMLMetadataURL    string `json:"saml_metadata_url"`
	AutoProvision      bool   `json:"auto_provision"`
	EmailDomains       string `json:"email_domains,omitempty"`
}

// SCIMConfig holds settings for RFC 7643/7644 inbound user provisioning.
type SCIMConfig struct {
	Enabled     bool   `json:"enabled"`
	BearerToken string `json:"bearer_token"`
}

// BackupConfig holds parameters for KyBackup capsules & recovery drills.
type BackupConfig struct {
	Dir string `json:"dir"`
	// Keep is how many capsule generations recoveryclient retains; it refuses values below 1.
	Keep int `json:"keep"`
	// DepositInterval is how often a paired instance seals and deposits a capsule to
	// KyRecovery. Zero disables the schedule; deposits then happen only on request.
	DepositInterval time.Duration `json:"deposit_interval"`
	// AllowPrivateRecovery admits private and CGNAT KyRecovery destinations (HTTPS still
	// required). Off by default: KyRecovery destinations must be public.
	AllowPrivateRecovery bool `json:"allow_private_recovery"`
	// CollectTimeout bounds one payload collection: database snapshot, blob verification and
	// the Restic bulk snapshot. Zero is unbounded (literal test configs only).
	CollectTimeout time.Duration `json:"collect_timeout"`
	// DrillDir is the restore drill's scratch root; DrillTimeout bounds one drill (zero is unbounded).
	DrillDir     string        `json:"drill_dir"`
	DrillTimeout time.Duration `json:"drill_timeout"`
}

// CaptchaConfig holds anti-abuse settings (PoW default, Turnstile, Friendly).
type CaptchaConfig struct {
	Provider      string `json:"provider"` // "pow", "turnstile", "friendly", "none"
	SiteKey       string `json:"site_key"`
	SecretKey     string `json:"secret_key"`
	DifficultyPoW int    `json:"difficulty_pow"`
}

// MinDepositInterval is the shortest schedule accepted: each run snapshots the whole database
// and uploads it, and KyRecovery admits 60 deposits per token per 15 minutes.
const MinDepositInterval = 15 * time.Minute

// DefaultAppName is the service name an unconfigured instance runs under. Capsules are sealed
// under it, so the restore CLI has to agree with it without loading a whole Config.
const DefaultAppName = "KyDrive"

// LoadFromEnv initializes a Config struct populated from environment variables with sensible defaults.
func LoadFromEnv() (*Config, error) { return load(false) }

// LoadExisting is LoadFromEnv for operator commands on an existing deployment: a missing
// keyfile or SQLite database is refused, never created.
func LoadExisting() (*Config, error) {
	cfg, err := load(true)
	if err != nil || cfg.Database.Driver != "sqlite" {
		return cfg, err
	}
	path := cfg.Database.SQLitePath()
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no existing database at %s (check KY_DATA_DIR/KY_DB_DSN): %w", path, err)
	}
	return cfg, nil
}

// identityKeyFile is the identity seed's path: KYDRIVE_IDENTITY_KEY_FILE, else <dataDir>/identity.key.
func identityKeyFile(dataDir string) string {
	return getEnv("KYDRIVE_IDENTITY_KEY_FILE", filepath.Join(dataDir, "identity.key"))
}

// loadIdentityKey reads the identity seed, creating it unless existing. An operator command
// never mints one: the server does, and a key no device learned need not be backed up.
func loadIdentityKey(dataDir string, existing bool) (ed25519.PrivateKey, error) {
	path := identityKeyFile(dataDir)
	if getEnv("KYDRIVE_IDENTITY_KEY_FILE", "") != "" && !filepath.IsAbs(path) {
		return nil, fmt.Errorf("KYDRIVE_IDENTITY_KEY_FILE must be an absolute path")
	}
	var seed []byte
	var err error
	if existing {
		seed, err = keyfile.Load(path, ed25519.SeedSize)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
	} else {
		seed, err = keyfile.LoadOrCreate(path, ed25519.SeedSize)
	}
	if err != nil {
		return nil, fmt.Errorf("KYDRIVE_IDENTITY_KEY_FILE: %w", err)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func load(existing bool) (*Config, error) {
	if hostedBuild && os.Getenv("KYDRIVE_TENANCY") != "multi" {
		return nil, errHostedMode
	}
	for _, key := range placeholderChecked {
		if strings.Contains(strings.ToLower(os.Getenv(key)), "replace-with") {
			return nil, fmt.Errorf("%s still holds the example placeholder; generate a value (openssl rand -hex 32)", key)
		}
	}
	var invalid []string
	envInt := func(key string, def int) int {
		v, err := getEnvInt(key, def)
		if err != nil {
			invalid = append(invalid, key)
		}
		return v
	}
	envBool := func(key string, def bool) bool {
		v, err := getEnvBool(key, def)
		if err != nil {
			invalid = append(invalid, key)
		}
		return v
	}

	port := envInt("KY_PORT", envInt("PORT", 8080))
	host := getEnv("KY_HOST", "0.0.0.0")
	appURL := getEnv("KY_APP_URL", fmt.Sprintf("http://localhost:%d", port))
	appName := getEnv("KY_APP_NAME", DefaultAppName)
	env := getEnv("KY_ENV", "development")
	if env != "production" && env != "development" {
		return nil, fmt.Errorf("KY_ENV must be production or development, got %q", env)
	}

	driver := strings.ToLower(getEnv("KY_DB_DRIVER", "sqlite"))
	dataDir := getEnv("KY_DATA_DIR", "./data")
	defaultDSN := fmt.Sprintf("%s/ky_server.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dataDir)
	if driver == "sqlite3" {
		driver = "sqlite"
	}
	if driver == "postgres" || driver == "postgresql" || driver == "pgx" {
		driver = "postgres"
		defaultDSN = "postgres://postgres:postgres@localhost:5432/ky_server?sslmode=disable"
	}
	dsn := getEnv("KY_DB_DSN", defaultDSN)

	// Validate tenancy before any key can be created. Multi mode always reads retained,
	// externally provisioned keys, even while the remaining startup gates are closed.
	tenancy := getEnv("KYDRIVE_TENANCY", "single")
	if tenancy != "single" && tenancy != "multi" {
		return nil, fmt.Errorf("KYDRIVE_TENANCY must be single or multi, not %q", tenancy)
	}
	multi := tenancy == "multi"
	if multi {
		if err := replicaKeyPaths(dataDir); err != nil {
			return nil, fmt.Errorf("KYDRIVE_TENANCY=multi: %w", err)
		}
	}

	sessionSecret := getEnv("KY_SESSION_SECRET", "")
	// The file form lets a shell-less image take the secret from a Docker or Kubernetes secret.
	if file := os.Getenv("KY_SESSION_SECRET_FILE"); file != "" {
		secret, err := applysetup.Secret(file)
		if err != nil {
			return nil, fmt.Errorf("KY_SESSION_SECRET_FILE: %w", err)
		}
		if sessionSecret != "" && sessionSecret != secret {
			return nil, fmt.Errorf("KY_SESSION_SECRET and KY_SESSION_SECRET_FILE disagree")
		}
		sessionSecret = secret
	}
	if env == "production" && sessionSecret == "" {
		return nil, fmt.Errorf("KY_SESSION_SECRET is required in production")
	}
	if sessionSecret == "" {
		sessionSecret = generateRandomHex(32)
	}
	if len(sessionSecret) < crypto.MinHMACKeyBytes {
		return nil, fmt.Errorf("KY_SESSION_SECRET must contain at least %d bytes", crypto.MinHMACKeyBytes)
	}
	kysignonHMAC := getEnv("KY_KYSIGNON_HMAC_SECRET", "")
	if kysignonHMAC != "" && len(kysignonHMAC) < crypto.MinHMACKeyBytes {
		return nil, fmt.Errorf("KY_KYSIGNON_HMAC_SECRET must contain at least %d bytes", crypto.MinHMACKeyBytes)
	}

	encryptionKey, ok, err := keyfile.FromEnv("KY_ENCRYPTION_KEY", 32)
	if err != nil {
		return nil, fmt.Errorf("KY_ENCRYPTION_KEY: %w", err)
	}
	if multi && !ok {
		return nil, fmt.Errorf("KY_ENCRYPTION_KEY is required in multi mode; retain the deployment key outside KY_DATA_DIR")
	}
	keyPath := filepath.Join(dataDir, "encryption.key")
	if !ok && existing {
		if encryptionKey, err = keyfile.Load(keyPath, 32); err != nil {
			return nil, fmt.Errorf("no existing deployment key at %s (check KY_DATA_DIR or set KY_ENCRYPTION_KEY): %w", keyPath, err)
		}
	} else if !ok {
		encryptionKey, err = keyfile.LoadOrCreate(keyPath, 32)
		if err != nil {
			return nil, fmt.Errorf("encryption key: %w", err)
		}
	}
	_, statErr := os.Lstat(keyPath)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("encryption key: %w", statErr)
	}
	identityKey, err := loadIdentityKey(dataDir, existing || multi)
	if err != nil {
		return nil, err
	}
	if multi && identityKey == nil {
		return nil, fmt.Errorf("KYDRIVE_IDENTITY_KEY_FILE must hold an existing identity key in multi mode; no key is created")
	}
	tlsCertFile := getEnv("KYDRIVE_TLS_CERT_FILE", "")
	if tlsCertFile != "" && !filepath.IsAbs(tlsCertFile) {
		return nil, fmt.Errorf("KYDRIVE_TLS_CERT_FILE must be an absolute path")
	}
	drillDir := getEnv("KY_DRILL_DIR", filepath.Join(dataDir, "drill"))
	if !filepath.IsAbs(drillDir) && getEnv("KY_DRILL_DIR", "") != "" {
		return nil, fmt.Errorf("KY_DRILL_DIR must be an absolute path")
	}
	drillResidue, err := os.ReadDir(drillDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("recovery drill directory: %w", err)
	}
	collectTimeout, err := getEnvDuration("KY_BACKUP_COLLECT_TIMEOUT", 2*time.Hour)
	if err != nil || collectTimeout < time.Minute {
		return nil, fmt.Errorf("KY_BACKUP_COLLECT_TIMEOUT must be a duration of at least 1m")
	}
	drillTimeout, err := getEnvDuration("KY_DRILL_TIMEOUT", 2*time.Hour)
	if err != nil || drillTimeout < time.Minute {
		return nil, fmt.Errorf("KY_DRILL_TIMEOUT must be a duration of at least 1m")
	}

	depositInterval, err := getEnvDuration("KY_BACKUP_DEPOSIT_INTERVAL", 24*time.Hour)
	if err != nil {
		return nil, fmt.Errorf("KY_BACKUP_DEPOSIT_INTERVAL: %w", err)
	}
	if depositInterval != 0 && depositInterval < MinDepositInterval {
		return nil, fmt.Errorf("KY_BACKUP_DEPOSIT_INTERVAL: %s is below the %s minimum (0 disables)", depositInterval, MinDepositInterval)
	}

	backupKeep := envInt("KY_BACKUP_KEEP", 7)
	if backupKeep < 1 {
		return nil, fmt.Errorf("KY_BACKUP_KEEP: must be at least 1, got %d", backupKeep)
	}

	trustedProxies, err := ParseTrustedProxies(getEnv("KY_TRUSTED_PROXIES", ""))
	if err != nil {
		return nil, fmt.Errorf("KY_TRUSTED_PROXIES: %w", err)
	}
	exemptNetworks, err := netallow.Parse(getEnv("KY_RATE_LIMIT_EXEMPT_NETWORKS", ""))
	if err != nil {
		return nil, fmt.Errorf("KY_RATE_LIMIT_EXEMPT_NETWORKS: %w", err)
	}
	ssoStartPerMinute, err := getEnvInt("KY_RATE_LIMIT_SSO_START_PER_MINUTE", DefaultSSOStartPerMinute)
	if err != nil || ssoStartPerMinute < 1 {
		return nil, fmt.Errorf("KY_RATE_LIMIT_SSO_START_PER_MINUTE: must be a positive integer")
	}

	readTimeout, err := getEnvDuration("KY_READ_TIMEOUT", 5*time.Minute)
	if err != nil || readTimeout < 15*time.Second || readTimeout > 15*time.Minute {
		return nil, fmt.Errorf("KY_READ_TIMEOUT must be between 15s and 15m")
	}
	writeTimeout, err := getEnvDuration("KY_WRITE_TIMEOUT", 5*time.Minute)
	if err != nil || writeTimeout < 15*time.Second || writeTimeout > 15*time.Minute {
		return nil, fmt.Errorf("KY_WRITE_TIMEOUT must be between 15s and 15m")
	}
	auditRetention, err := getEnvDuration("KYDRIVE_AUDIT_RETENTION", 0)
	if err != nil || auditRetention != 0 && auditRetention < time.Hour {
		return nil, fmt.Errorf("KYDRIVE_AUDIT_RETENTION must be 0 (keep for good) or a duration of at least 1h")
	}
	maxFile, err := getEnvSize("KYDRIVE_MAX_FILE_SIZE", 10<<30)
	if err != nil {
		return nil, err
	}
	completionCell := envInt("KYDRIVE_COMPLETION_CELL_LIMIT", 64)
	completionOrg := envInt("KYDRIVE_COMPLETION_ORG_LIMIT", 4)
	completionQueue := envInt("KYDRIVE_COMPLETION_QUEUE_LIMIT", 32)
	if len(invalid) == 0 {
		if completionCell < 1 || completionCell > 10000 {
			return nil, fmt.Errorf("KYDRIVE_COMPLETION_CELL_LIMIT must be between 1 and 10000")
		}
		if completionOrg < 1 || completionOrg > 1000 {
			return nil, fmt.Errorf("KYDRIVE_COMPLETION_ORG_LIMIT must be between 1 and 1000")
		}
		if completionQueue < 1 || completionQueue > 10000 {
			return nil, fmt.Errorf("KYDRIVE_COMPLETION_QUEUE_LIMIT must be between 1 and 10000")
		}
	}
	issuer := getEnv("KY_KYSIGNON_ISSUER", "")
	if multi && !multiTenantBuild {
		return nil, fmt.Errorf("KYDRIVE_TENANCY=multi is not available in this release")
	}
	var domains string
	if !multi {
		domains, err = parseSSOEmailDomains(os.Getenv(ssoEmailDomainsEnv))
		if err != nil {
			return nil, err
		}
	}
	if hostedBuild {
		if err := hostedIssuer(issuer); err != nil {
			return nil, err
		}
	} else if multiTenantBuild && (multi || issuer != "") {
		if err := testIssuer(issuer); err != nil {
			return nil, err
		}
	}
	peopleFolders := envBool("KYDRIVE_PEOPLE_FOLDERS", false)
	if peopleFolders && !multi {
		return nil, fmt.Errorf("KYDRIVE_PEOPLE_FOLDERS needs KYDRIVE_TENANCY=multi")
	}
	assetLinks := strings.TrimSpace(getEnv("KY_ANDROID_ASSETLINKS_JSON", ""))
	if assetLinks != "" {
		if !multi {
			return nil, fmt.Errorf("KY_ANDROID_ASSETLINKS_JSON needs KYDRIVE_TENANCY=multi")
		}
		if err := validAssetLinks(assetLinks); err != nil {
			return nil, err
		}
	}
	cells, storage, err := hostedStorage(multi)
	if err != nil {
		return nil, err
	}

	sessionTTL := 7 * 24 * time.Hour
	if multi {
		sessionTTL = 24 * time.Hour
	}

	cfg := &Config{
		ObjectStorage: storage,
		Server: ServerConfig{
			Host:             host,
			Port:             port,
			AppURL:           strings.TrimRight(appURL, "/"),
			AppName:          appName,
			ReadTimeout:      readTimeout,
			WriteTimeout:     writeTimeout,
			Environment:      env,
			OperatedByBusnes: envBool("KY_OPERATED_BY_BUSNES", false),

			AndroidAssetLinks: assetLinks,
		},
		Database: DatabaseConfig{
			Driver:          driver,
			DSN:             dsn,
			DataDir:         dataDir,
			Tenancy:         tenancy,
			StaffOrg:        getEnv("KYDRIVE_STAFF_ORG", ""),
			Cells:           cells,
			PeopleFolders:   peopleFolders,
			MaxOpenConns:    envInt("KY_DB_MAX_OPEN_CONNS", 25),
			MaxIdleConns:    envInt("KY_DB_MAX_IDLE_CONNS", 5),
			ConnMaxLifetime: 15 * time.Minute,
		},
		Security: SecurityConfig{
			SessionSecret:           sessionSecret,
			EncryptionKey:           encryptionKey,
			KeyInDataDir:            statErr == nil || len(drillResidue) > 0,
			IdentityKey:             identityKey,
			TLSCertFile:             tlsCertFile,
			TLSPinProbe:             envBool("KYDRIVE_TLS_PIN_PROBE", false),
			CookieSecure:            envBool("KY_COOKIE_SECURE", env == "production"),
			CookieDomain:            getEnv("KY_COOKIE_DOMAIN", ""),
			SessionTTL:              sessionTTL,
			TrustedProxies:          trustedProxies,
			RateLimitExemptNetworks: exemptNetworks.String(),
			SSOStartPerMinute:       ssoStartPerMinute,
		},
		SSO: SSOConfig{
			Enabled:            envBool("KY_SSO_ENABLED", true),
			KySignOnIssuer:     issuer,
			KySignOnClientID:   getEnv("KY_KYSIGNON_CLIENT_ID", ""),
			KySignOnSecret:     getEnv("KY_KYSIGNON_SECRET", ""),
			KySignOnHMACSecret: kysignonHMAC,
			GenericOIDCIssuer:  getEnv("KY_OIDC_ISSUER", ""),
			SAMLMetadataURL:    getEnv("KY_SAML_METADATA_URL", ""),
			AutoProvision:      envBool("KY_SSO_AUTO_PROVISION", false),
			EmailDomains:       domains,
		},
		SCIM: SCIMConfig{
			// Multi mode has no inbound SCIM (/scim/v2 answers 404), so it needs no token.
			Enabled:     envBool("KY_SCIM_ENABLED", !multi),
			BearerToken: getEnv("KY_SCIM_TOKEN", generateRandomHex(24)),
		},
		Backup: BackupConfig{
			Dir:                  getEnv("KY_BACKUP_DIR", ""),
			Keep:                 backupKeep,
			DepositInterval:      depositInterval,
			AllowPrivateRecovery: envBool("KY_BACKUP_ALLOW_PRIVATE_RECOVERY", false),
			CollectTimeout:       collectTimeout,
			DrillDir:             filepath.Clean(drillDir),
			DrillTimeout:         drillTimeout,
		},
		Captcha: CaptchaConfig{
			Provider:      getEnv("KY_CAPTCHA_PROVIDER", "pow"),
			SiteKey:       getEnv("KY_CAPTCHA_SITE_KEY", ""),
			SecretKey:     getEnv("KY_CAPTCHA_SECRET_KEY", ""),
			DifficultyPoW: envInt("KY_CAPTCHA_POW_DIFFICULTY", 100000),
		},
		Drive: DriveConfig{
			MaxFileSize:          maxFile,
			CompletionCellLimit:  completionCell,
			CompletionOrgLimit:   completionOrg,
			CompletionQueueLimit: completionQueue,
			AuditRetention:       auditRetention,
		},
	}

	if len(invalid) > 0 {
		return nil, fmt.Errorf("unparseable value for %s", strings.Join(invalid, ", "))
	}

	if file, witnessKey := getEnv("KYDRIVE_VAULT_PUBLISHER_KEY_FILE", ""), getEnv("KYDRIVE_VAULT_WITNESS_KEY", ""); file != "" || witnessKey != "" {
		if !filepath.IsAbs(file) || witnessKey == "" {
			return nil, errors.New("vault requires an absolute KYDRIVE_VAULT_PUBLISHER_KEY_FILE and KYDRIVE_VAULT_WITNESS_KEY")
		}
		if cfg.Vault.Publisher, err = vault.ReadSigningKey(file); err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_PUBLISHER_KEY_FILE: %w", err)
		}
		if cfg.Vault.Witness, err = vault.ParsePublicKey(witnessKey); err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_WITNESS_KEY: %w", err)
		}
		if string(cfg.Vault.Publisher.Public().Bytes()) == string(cfg.Vault.Witness.Bytes()) {
			return nil, errors.New("vault publisher and witness require independent signing keys")
		}
	}
	if raw := getEnv("KYDRIVE_VAULT_GATEWAY_KEY", ""); raw != "" {
		key, err := base64.StdEncoding.DecodeString(raw)
		if cfg.Vault.Publisher == nil || err != nil || len(key) != ed25519.PublicKeySize {
			return nil, errors.New("KYDRIVE_VAULT_GATEWAY_KEY requires vault keys and a base64 Ed25519 public key")
		}
		cfg.Vault.Gateway = key
	}
	if raw := getEnv("KYDRIVE_VAULT_BROWSER_ORIGIN", ""); raw != "" {
		if !vaultBrowserBuild {
			return nil, errors.New("KYDRIVE_VAULT_BROWSER_ORIGIN is not available in this release")
		}
		if cfg.Vault.Publisher == nil || cfg.Vault.Witness == nil {
			return nil, errors.New("KYDRIVE_VAULT_BROWSER_ORIGIN requires vault publisher and witness keys")
		}
		cfg.Vault.BrowserOrigin, err = vaultBrowserOrigin(raw, cfg.Server.AppURL, env == "development")
		if err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_BROWSER_ORIGIN: %w", err)
		}
	}
	if raw := getEnv("KYDRIVE_VAULT_WITNESS_URL", ""); raw != "" {
		if cfg.Vault.Publisher == nil || cfg.Vault.Witness == nil {
			return nil, errors.New("KYDRIVE_VAULT_WITNESS_URL requires vault publisher and witness keys")
		}
		if cfg.Vault.WitnessURL, err = httpsOrigin(raw, env == "development"); err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_WITNESS_URL: %w", err)
		}
	}
	if key, raw := getEnv("KYDRIVE_VAULT_SEEN_WITNESS_KEY", ""), getEnv("KYDRIVE_VAULT_SEEN_WITNESS_URL", ""); key != "" || raw != "" {
		if key == "" || raw == "" || cfg.Vault.WitnessURL == "" {
			return nil, errors.New("KYDRIVE_VAULT_SEEN_WITNESS_KEY and KYDRIVE_VAULT_SEEN_WITNESS_URL are set together, with KYDRIVE_VAULT_WITNESS_URL")
		}
		if cfg.Vault.SeenWitness, err = vault.ParsePublicKey(key); err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_SEEN_WITNESS_KEY: %w", err)
		}
		if string(cfg.Vault.SeenWitness.Bytes()) == string(cfg.Vault.Witness.Bytes()) {
			return nil, errors.New("the seen-heads witness requires its own key, not the feed witness's")
		}
		if cfg.Vault.SeenWitnessURL, err = httpsOrigin(raw, env == "development"); err != nil {
			return nil, fmt.Errorf("KYDRIVE_VAULT_SEEN_WITNESS_URL: %w", err)
		}
		if cfg.Vault.SeenWitnessURL == cfg.Vault.WitnessURL {
			return nil, errors.New("the seen-heads witness requires its own host, not the feed witness's")
		}
	}
	if raw := getEnv("KYDRIVE_VAULT_WITNESS_PINS", ""); raw != "" {
		if cfg.Vault.WitnessURL == "" {
			return nil, errors.New("KYDRIVE_VAULT_WITNESS_PINS requires KYDRIVE_VAULT_WITNESS_URL")
		}
		// A pin is checked only in the TLS handshake: over plain HTTP (development's loopback
		// witness) it would check nothing, so pins need an https witness in every build.
		if !strings.HasPrefix(cfg.Vault.WitnessURL, "https://") {
			return nil, errors.New("KYDRIVE_VAULT_WITNESS_PINS requires an https KYDRIVE_VAULT_WITNESS_URL")
		}
		for _, field := range strings.Split(raw, ",") {
			pin, err := base64.StdEncoding.DecodeString(strings.TrimSpace(field))
			if err != nil || len(pin) != sha256.Size {
				return nil, errors.New("KYDRIVE_VAULT_WITNESS_PINS must list base64 SHA-256 SPKI digests")
			}
			cfg.Vault.WitnessPins = append(cfg.Vault.WitnessPins, pin)
		}
	}
	// Hosted: the server's own witness reads (the self-check, the notice tool) need pinned TLS
	// 1.3 (rollback spec §6.1), so the hosted build with vault keys does not start without an
	// https witness URL and its pins, whatever KY_ENV says. Only the non-hosted builds are exempt.
	if hostedBuild && cfg.Vault.Publisher != nil && cfg.Vault.Witness != nil && len(cfg.Vault.WitnessPins) == 0 {
		return nil, errors.New("a multi-tenant install with vault keys requires an https KYDRIVE_VAULT_WITNESS_URL and KYDRIVE_VAULT_WITNESS_PINS")
	}
	if err := loadRestoreTrust(cfg, env == "development"); err != nil {
		return nil, err
	}
	if cpMain, cpSandbox := getEnv("KYDRIVE_CRYPTPAD_ORIGIN", ""), getEnv("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN", ""); cpMain != "" || cpSandbox != "" {
		if cfg.Vault.Publisher == nil || cfg.Vault.Witness == nil {
			return nil, errors.New("KYDRIVE_CRYPTPAD_ORIGIN and KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN require vault publisher and witness keys")
		}
		origins, err := CryptPadOrigins(VaultConfig{CryptPadOrigin: cpMain, CryptPadSandboxOrigin: cpSandbox}, cfg.Server.AppURL, env == "development")
		if err != nil {
			return nil, err
		}
		cfg.Vault.CryptPadOrigin, cfg.Vault.CryptPadSandboxOrigin = origins[0], origins[1]
	}
	// The Enterprise Key Steward is designed, not built: a configuration that relies on it
	// refuses to start rather than run without it.
	if steward := getEnv("KYDRIVE_KEY_STEWARD", ""); steward != "" && steward != "off" {
		return nil, errors.New("KYDRIVE_KEY_STEWARD: the Enterprise Key Steward is not built in this release; unset it or set it to off")
	}
	if file := os.Getenv("KY_SCIM_TOKEN_FILE"); file != "" {
		token, err := applysetup.Secret(file)
		if err != nil {
			return nil, err
		}
		if explicit := os.Getenv("KY_SCIM_TOKEN"); explicit != "" && explicit != token {
			return nil, fmt.Errorf("conflicting SCIM token sources")
		}
		cfg.SCIM.BearerToken = token
	}
	if rawURL, file := getEnv("KYDRIVE_KYPOST_URL", ""), getEnv("KYDRIVE_KYPOST_SECRET_FILE", ""); rawURL != "" || file != "" {
		if cfg.Drive.KyPostURL, err = KyPostURL(rawURL); err != nil {
			return nil, fmt.Errorf("KYDRIVE_KYPOST_URL: %w", err)
		}
		if file == "" {
			return nil, fmt.Errorf("KYDRIVE_KYPOST_URL needs KYDRIVE_KYPOST_SECRET_FILE")
		}
		secret, err := applysetup.Secret(file)
		if err != nil {
			return nil, fmt.Errorf("KYDRIVE_KYPOST_SECRET_FILE: %w", err)
		}
		if len(strings.TrimSpace(secret)) < 32 {
			return nil, fmt.Errorf("KYDRIVE_KYPOST_SECRET_FILE: the secret must be at least 32 bytes")
		}
		cfg.Drive.KyPostSecret = []byte(strings.TrimSpace(secret))
	}
	if env == "production" && cfg.SCIM.Enabled && os.Getenv("KY_SCIM_TOKEN") == "" && os.Getenv("KY_SCIM_TOKEN_FILE") == "" {
		return nil, fmt.Errorf("KY_SCIM_TOKEN is required for production provisioning")
	}
	return cfg, nil
}

func getEnv(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok && strings.TrimSpace(val) != "" {
		return strings.TrimSpace(val)
	}
	return defaultVal
}

// placeholderChecked are secrets the example env files ship as "replace-with-..." text.
var placeholderChecked = []string{"KY_SESSION_SECRET", "KY_KYSIGNON_SECRET", "KY_KYSIGNON_HMAC_SECRET", "KY_SCIM_TOKEN", "KY_ADMIN_PASSWORD"}

// getEnvInt treats a blank value as unset; anything else must parse.
func getEnvInt(key string, defaultVal int) (int, error) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return defaultVal, nil
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return defaultVal, err
	}
	return n, nil
}

func getEnvBool(key string, defaultVal bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "":
		return defaultVal, nil
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	}
	return defaultVal, fmt.Errorf("%s is not a boolean", key)
}

// getEnvDuration parses a Go duration such as "24h" or "90m". Negative is refused; "0" disables.
func getEnvDuration(key string, defaultVal time.Duration) (time.Duration, error) {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return defaultVal, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(val))
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("%s is negative", val)
	}
	return d, nil
}

// getEnvSize parses a whole number of MiB, GiB or TiB between 1 MiB and 1 TiB.
func getEnvSize(key string, defaultVal int64) (int64, error) {
	val := getEnv(key, "")
	if val == "" {
		return defaultVal, nil
	}
	for unit, shift := range map[string]int{"MiB": 20, "GiB": 30, "TiB": 40} {
		if n, err := strconv.ParseInt(strings.TrimSuffix(val, unit), 10, 64); err == nil && strings.HasSuffix(val, unit) && n >= 1 && n <= 1<<(40-shift) {
			return n << shift, nil
		}
	}
	return 0, fmt.Errorf("%s must be a whole number of MiB, GiB or TiB between 1MiB and 1TiB, got %q", key, val)
}

func generateRandomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never returns an error since Go 1.24; it crashes the program instead
	return hex.EncodeToString(b)
}

// ParseTrustedProxies parses a comma-separated list of IPs and CIDR blocks into prefixes.
// A bare IP becomes a single-address prefix. An unparsable entry is a startup error: a
// silently dropped proxy would make the server ignore its X-Forwarded-For and lump every
// client behind it into one rate-limit bucket.
func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if strings.Contains(field, "/") {
			prefix, err := netip.ParsePrefix(field)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", field, err)
			}
			// Checked after unmapping: a mapped form like ::ffff:0.0.0.0/96 has Bits() == 96
			// here but means 0.0.0.0/0 once rewritten, and would otherwise slip the guard.
			masked := unmapPrefix(prefix).Masked()
			if masked.Bits() == 0 {
				return nil, fmt.Errorf("trusted proxy %q trusts every address; list the proxy's own address or subnet instead", field)
			}
			out = append(out, masked)
			continue
		}
		addr, err := netip.ParseAddr(field)
		if err != nil {
			return nil, fmt.Errorf("invalid IP %q: %w", field, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// unmapPrefix rewrites an IPv4-mapped IPv6 prefix as the plain IPv4 one it means. Peers are
// unmapped before the allowlist is consulted, and netip.Prefix.Contains never matches across
// families, so a mapped entry would otherwise match nothing at all.
func unmapPrefix(p netip.Prefix) netip.Prefix {
	if !p.Addr().Is4In6() || p.Bits() < 96 {
		return p
	}
	return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
}

// KyPostURL checks a KyPost base URL, from the environment or from KyIdentity, and returns it
// without a trailing slash: https, a host, nothing else.
func KyPostURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("must be https://host with no path or credentials")
	}
	return strings.TrimSuffix(raw, "/"), nil
}

func vaultBrowserOrigin(raw, appURL string, development bool) (string, error) {
	base, err := httpsOrigin(raw, development)
	if err != nil {
		return "", err
	}
	if appURL != "" {
		appOrigin, err := originOf(appURL)
		if err != nil {
			return "", fmt.Errorf("KY_APP_URL: %w", err)
		}
		if appOrigin == base {
			return "", errors.New("must be separate from KY_APP_URL")
		}
	}
	return base, nil
}

// ValidOrigin parses raw as a canonical bare HTTPS origin (or loopback HTTP in development),
// rejecting wildcards, whitespace, credentials, paths, queries, fragments and invalid hosts.
func ValidOrigin(raw string, development bool) (string, error) {
	return httpsOrigin(raw, development)
}

// CryptPadOrigins validates and canonicalizes the configured CryptPad main and sandbox origins.
// When neither is set it returns nil, nil. Partial, malformed, duplicate or KY_APP_URL-matching
// origins are rejected.
func CryptPadOrigins(v VaultConfig, appURL string, development bool) ([]string, error) {
	if v.CryptPadOrigin == "" && v.CryptPadSandboxOrigin == "" {
		return nil, nil
	}
	if v.CryptPadOrigin == "" || v.CryptPadSandboxOrigin == "" {
		return nil, errors.New("KYDRIVE_CRYPTPAD_ORIGIN and KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN must both be set")
	}
	mainOrigin, err := httpsOrigin(v.CryptPadOrigin, development)
	if err != nil {
		return nil, fmt.Errorf("KYDRIVE_CRYPTPAD_ORIGIN: %w", err)
	}
	sandboxOrigin, err := httpsOrigin(v.CryptPadSandboxOrigin, development)
	if err != nil {
		return nil, fmt.Errorf("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN: %w", err)
	}
	if mainOrigin == sandboxOrigin {
		return nil, errors.New("KYDRIVE_CRYPTPAD_ORIGIN and KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN must be distinct origins")
	}
	if appURL != "" {
		appOrigin, err := originOf(appURL)
		if err != nil {
			return nil, fmt.Errorf("KY_APP_URL: %w", err)
		}
		if mainOrigin == appOrigin {
			return nil, errors.New("KYDRIVE_CRYPTPAD_ORIGIN: must be separate from KY_APP_URL")
		}
		if sandboxOrigin == appOrigin {
			return nil, errors.New("KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN: must be separate from KY_APP_URL")
		}
	}
	return []string{mainOrigin, sandboxOrigin}, nil
}

// httpsOrigin is raw as a canonical bare origin: HTTPS, or loopback HTTP in development.
func httpsOrigin(raw string, development bool) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("must be an HTTPS origin without credentials, path or query")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || r == '%' || unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("must be an HTTPS origin without credentials, path or query")
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" ||
		strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("must be an HTTPS origin without credentials, path or query")
	}
	host, isIPv6, err := canonicalOriginHost(u.Hostname(), strings.HasPrefix(u.Host, "["))
	if err != nil {
		return "", errors.New("must be an HTTPS origin with a valid host and no wildcards")
	}
	port, err := validOriginPort(u.Port())
	if err != nil {
		return "", errors.New("must be an HTTPS origin with a valid port")
	}
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(development && u.Scheme == "http" && loopback) {
		return "", errors.New("HTTPS is required outside loopback development")
	}
	return formatOrigin(u.Scheme, host, isIPv6, port), nil
}

// canonicalOriginHost normalizes host to its canonical ASCII form: compressed lowercase IPv6
// (when bracketed), dotted-quad IPv4, or lowercase IDNA Lookup ASCII DNS name. Legacy numeric
// IPv4 forms (shorthand, decimal, octal, hex), zone IDs, wildcards and trailing dots are refused.
func canonicalOriginHost(host string, bracketed bool) (string, bool, error) {
	if host == "" {
		return "", false, errors.New("empty host")
	}
	if bracketed {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false, errors.New("invalid IPv6 host")
		}
		return addr.String(), true, nil
	}
	if strings.ContainsRune(host, ':') {
		return "", false, errors.New("unbracketed IPv6 host")
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false, err
	}
	ascii = strings.ToLower(ascii)
	if addr, err := netip.ParseAddr(ascii); err == nil && addr.Is4() {
		return addr.String(), false, nil
	}
	// WHATWG URL §3.5 parses any host whose final label is decimal digits or 0x-prefixed hex
	// as an IPv4 address; refuse any non-dotted-quad form rather than accepting alternate spellings.
	if endsInNumber(ascii) {
		return "", false, errors.New("non-canonical numeric host")
	}
	if !validASCIIHost(ascii) {
		return "", false, errors.New("invalid DNS host")
	}
	return ascii, false, nil
}

// endsInNumber reports whether the final label of a lowercased ASCII host is all decimal digits
// or a 0x-prefixed hex number (the WHATWG URL IPv4 trigger).
func endsInNumber(host string) bool {
	last := host
	if i := strings.LastIndexByte(host, '.'); i >= 0 {
		last = host[i+1:]
	}
	if last == "" {
		return false
	}
	if strings.HasPrefix(last, "0x") {
		for i := 2; i < len(last); i++ {
			c := last[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}

// validASCIIHost checks an already-lowercased ASCII RFC 1035/1123 hostname without trailing dot.
func validASCIIHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validOriginPort(port string) (string, error) {
	if port == "" {
		return "", nil
	}
	if len(port) > 5 || port[0] == '0' {
		return "", errors.New("invalid port")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return "", errors.New("invalid port")
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid port")
	}
	return port, nil
}

func formatOrigin(scheme, host string, isIPv6 bool, port string) string {
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if isIPv6 {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}

// originOf parses raw and returns its canonical scheme://host[:port] origin without a default port.
func originOf(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("must have a valid HTTP(S) origin")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		strings.HasSuffix(u.Host, ":") || strings.ContainsRune(u.Host, '%') {
		return "", errors.New("must have a valid HTTP(S) origin")
	}
	host, isIPv6, err := canonicalOriginHost(u.Hostname(), strings.HasPrefix(u.Host, "["))
	if err != nil {
		return "", errors.New("must have a valid canonical origin host")
	}
	port, err := validOriginPort(u.Port())
	if err != nil {
		return "", errors.New("must have a valid port")
	}
	return formatOrigin(u.Scheme, host, isIPv6, port), nil
}

// testIssuer refuses an issuer outside the reserved .test domain (RFC 2606). The
// end-to-end test build applies it at startup so a test image deployed by mistake
// against a real issuer cannot serve.
func testIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	host := ""
	if err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(host, ".test") || len(host) <= len(".test") {
		return fmt.Errorf("this end-to-end test build serves only an https KY_KYSIGNON_ISSUER under .test, got %q", issuer)
	}
	return nil
}

// loadRestoreTrust reads the restore notice trust and the restart report target.
func loadRestoreTrust(cfg *Config, development bool) error {
	deployment, keys := getEnv("KYDRIVE_VAULT_DEPLOYMENT", ""), getEnv("KYDRIVE_VAULT_RESTORE_KEYS", "")
	if deployment != "" || keys != "" {
		if cfg.Vault.Publisher == nil || cfg.Vault.Witness == nil {
			return errors.New("KYDRIVE_VAULT_DEPLOYMENT and KYDRIVE_VAULT_RESTORE_KEYS require vault publisher and witness keys")
		}
		if !vault.ValidDeployment(deployment) || keys == "" {
			return errors.New("KYDRIVE_VAULT_DEPLOYMENT (letters, digits, '.', ':', '_', '-', at most 128) and KYDRIVE_VAULT_RESTORE_KEYS are set together")
		}
		parts := strings.Split(keys, ",")
		if len(parts) > vault.MaxNoticeKeys {
			return fmt.Errorf("KYDRIVE_VAULT_RESTORE_KEYS lists at most %d keys", vault.MaxNoticeKeys)
		}
		for _, part := range parts {
			key, err := vault.ParsePublicKey(part)
			if err != nil {
				return fmt.Errorf("KYDRIVE_VAULT_RESTORE_KEYS: %w", err)
			}
			if string(key.Bytes()) == string(cfg.Vault.Witness.Bytes()) || string(key.Bytes()) == string(cfg.Vault.Publisher.Public().Bytes()) {
				return errors.New("KYDRIVE_VAULT_RESTORE_KEYS must differ from the vault publisher and witness keys")
			}
			cfg.Vault.RestoreKeys = append(cfg.Vault.RestoreKeys, key)
		}
		cfg.Vault.Deployment = deployment
	}
	if raw := getEnv("KYDRIVE_VAULT_RESTART_REPORT_URL", ""); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || u.Host == "" || u.Fragment != "" || !(u.Scheme == "https" || development && u.Scheme == "http" && loopbackHost(u.Hostname())) {
			return errors.New("KYDRIVE_VAULT_RESTART_REPORT_URL must be an https URL without credentials")
		}
		cfg.Vault.RestartReportURL = u.String()
		if file := getEnv("KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE", ""); file != "" {
			token, err := applysetup.Secret(file)
			if err != nil {
				return fmt.Errorf("KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE: %w", err)
			}
			cfg.Vault.RestartReportToken = strings.TrimSpace(string(token))
		}
		if file := getEnv("KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE", ""); file != "" {
			key, err := applysetup.Secret(file)
			if err != nil {
				return fmt.Errorf("KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE: %w", err)
			}
			if key = strings.TrimSpace(key); len(key) < 32 {
				return errors.New("KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE must hold at least 32 bytes")
			}
			cfg.Vault.RestartReportKey = []byte(key)
		}
	} else if getEnv("KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE", "") != "" || getEnv("KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE", "") != "" {
		return errors.New("KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE and KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE require KYDRIVE_VAULT_RESTART_REPORT_URL")
	}
	return nil
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// restartReportOrgContext names the derivation of the org-tag key from the deployment key.
const restartReportOrgContext = "kydrive:vault-restart-report:org-tag:v1"

// RestartReportOrgKey is the key of a restart report's org tag: the configured
// KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE, or else HKDF-SHA256 of the deployment key under its own
// context, so every replica of a deployment tags an org the same way and no other use of the
// deployment key shares it.
func (c *Config) RestartReportOrgKey() []byte {
	if len(c.Vault.RestartReportKey) > 0 {
		return c.Vault.RestartReportKey
	}
	key, err := hkdf.Key(sha256.New, c.Security.EncryptionKey, nil, restartReportOrgContext, 32)
	if err != nil {
		return nil
	}
	return key
}
