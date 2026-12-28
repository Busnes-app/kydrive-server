# Config

## Purpose
Manages environment and file-based configuration loading, defaults, and type conversions for kydrive-server.

## Ownership
Owns environment variable parsing, configuration validation, default fallbacks, and security key generations.

## Local Contracts
- A nonempty `KYDRIVE_SSO_EMAIL_DOMAINS` overrides KyIdentity's suite domains for self-hosted browser sign-in. Load the comma-separated exact DNS names lowercase, reject invalid names, and ignore the override in multi mode. See `docs/PERMISSIONS.md`.
- `KY_SCIM_TOKEN_FILE` reads an existing private target-owned credential through `applysetup.Secret`; conflicting token sources fail. `KY_SESSION_SECRET_FILE` reads the session secret the same way (for shell-less images); a different `KY_SESSION_SECRET` beside it fails startup. Installer configuration references credentials, never embeds them. Startup merges only absent SSO settings, refusing operator conflicts and automatic provisioning; SCIM must already have the matching durable token.
- `LoadFromEnv() (*Config, error)` must supply safe, valid defaults for all subsystems. A blank variable means its default; an unparseable integer or boolean fails startup naming the variable. `KY_ENV` is `production` or `development` only. Any of `KY_SESSION_SECRET`, `KY_KYSIGNON_SECRET`, `KY_KYSIGNON_HMAC_SECRET`, `KY_SCIM_TOKEN`, `KY_ADMIN_PASSWORD` containing `replace-with` fails startup in every environment; `.env.runtime.example` ships them empty. An unreadable keyfile path or drill directory (other than absent) fails startup.
- Never log plaintext secrets or sensitive tokens.
- `KY_TRUSTED_PROXIES` is a comma-separated list of reverse-proxy IPs or CIDRs, empty by default, parsed once at startup into `[]netip.Prefix`; an unparsable entry fails startup. Only a request whose peer address is in the list may speak for another client through `X-Forwarded-For`. `0.0.0.0/0` and `::/0` are refused at startup; list only the proxy's own address or subnet.
- `KY_RATE_LIMIT_SSO_START_PER_MINUTE` (default `DefaultSSOStartPerMinute`, 300; a positive integer or startup fails naming it) is `Security.SSOStartPerMinute`, the per-address budget for pure sign-on starts. It enters the replica fingerprint only when changed (`TestSSOStartPerMinute`).
- `KY_RATE_LIMIT_EXEMPT_NETWORKS` (default empty) is validated at startup by `ky-primitives/netallow` and kept in its canonical form in `Security.RateLimitExemptNetworks`; an invalid, too-broad (wider than /16 or /48), loopback or over-256 list fails startup naming the variable. `internal/api` combines it with the admin setting.
- `KY_SESSION_SECRET` and a nonempty `KY_KYSIGNON_HMAC_SECRET` below `crypto.MinHMACKeyBytes` fail startup naming the variable, before any key file is created or read (`key_strength_test.go`).
- Production startup requires an explicit, durable `KY_SESSION_SECRET`. The encryption key comes from `KY_ENCRYPTION_KEY` when set, otherwise from the keyfile at `<DataDir>/encryption.key`, which `keyfile.LoadOrCreate` mints on first start; either is a valid production configuration. Any `<DataDir>/encryption.key` on disk sets `Security.KeyInDataDir`, even when `KY_ENCRYPTION_KEY` is set (a leftover or restored file), and so does any entry under the drill directory (`KY_DRILL_DIR`; an interrupted recovery drill leaves its opened capsule, key included, until the next drill sweeps it; must match `backup.DrillRoot`): a copy of the data directory then carries the key to its encrypted blobs, so startup and the Recovery screen warn.

- `KY_BACKUP_DEPOSIT_INTERVAL` is a Go duration (default `24h`), only the default for the schedule the admin screen stores; `0` is off, anything else below `MinDepositInterval` (15m) or negative fails startup. `KY_BACKUP_DIR` (default empty, off) is the sealed local-copy directory and `KY_BACKUP_KEEP` (default 7) how many to retain; below 1 fails startup because the lib refuses it at write time. `KY_BACKUP_ALLOW_PRIVATE_RECOVERY` (default false) admits RFC1918 and CGNAT KyRecovery destinations only.

- `KYDRIVE_TLS_CERT_FILE` (absolute when set, else refused at load; `Security.TLSCertFile`) names the reverse proxy's PEM certificate; read at each pin request, not at load, so a renewal needs no restart (`TestTLSCertFileMustBeAbsolute`). `KYDRIVE_TLS_PIN_PROBE` (bool, default false; `Security.TLSPinProbe`) lets the pin route sign a probed leaf when no file is set.
- `KYDRIVE_IDENTITY_KEY_FILE` (absolute when set; default `<DataDir>/identity.key`) holds the hex Ed25519 seed in `Security.IdentityKey` that signs TLS pin rollover. `LoadFromEnv` creates it once (`keyfile.LoadOrCreate`, 0600); `LoadExisting` only reads it and leaves nil when absent. A wrong-length or unreadable file fails startup and is never overwritten. Never rotated: linked devices hold its public half. `identity_key_test.go`.
- `KY_BACKUP_COLLECT_TIMEOUT` (default 2h) bounds one backup collection; `KY_DRILL_TIMEOUT` (default 2h) one drill; both refuse below 1m. `KY_DRILL_DIR` (default `<DataDir>/drill`, must be absolute when set) is the drill scratch root; the residue check above reads it.
- `LoadExisting()` is `LoadFromEnv` for operator commands on an existing deployment: it loads the keyfile with `keyfile.Load` (never mints one) unless `KY_ENCRYPTION_KEY` is set, and refuses a SQLite database file that does not exist, naming the expected path. `cmd/server` uses it for `bulk-init`, `deposit`, `backup-drill`, `export-capsule`, `set-directory-role`, and `rename-local-admin`; `init-admin` may create a first install.

- `KY_OPERATED_BY_BUSNES` (bool, default false; `Server.OperatedByBusnes`) is set only on installs busnes.app LLC runs. The public `/api/settings` reports it as `operated_by_busnes`, and the web sign-in and About show the brand line the operator line (Krotri: "Krotri, built on Ky Technologies.") instead of "Built on Ky Technologies." (ky-ui `brand.json`). It is not `KY_APP_NAME`, which stays the KyRecovery capsule identity. `TestOperatedByBusnesDefaultsOff`.


- `KYDRIVE_KYPOST_URL` (`https://host`, no path, query or credentials; `KyPostURL` also checks KyIdentity's) and `KYDRIVE_KYPOST_SECRET_FILE` (read through `applysetup.Secret`, at least 32 bytes once trimmed) pair KyPost from the environment (`Drive.KyPostURL`, `Drive.KyPostSecret`, never serialised); either alone or a bad value fails startup naming the variable. `kypost_test.go`.
- `KYDRIVE_TENANCY` is `single` (default) or `multi`, validated before any key creation (`Database.Tenancy`, with `KYDRIVE_STAFF_ORG` in `Database.StaffOrg`). Multi mode requires `KY_ENCRYPTION_KEY` and an existing private `KYDRIVE_IDENTITY_KEY_FILE` outside `KY_DATA_DIR` (resolved ancestors included); it never creates either key and refuses local `encryption.key`/`identity.key` copies. Release builds (`gate_release.go`, `//go:build !kye2e && !kyhosted`, `multiTenantBuild = false`) always refuse `KYDRIVE_TENANCY=multi` with `KYDRIVE_TENANCY=multi is not available in this release`. Two builds open multi-tenant startup: the `-tags kye2e` suite end-to-end test build (`gate_kye2e.go`), which refuses any `KY_KYSIGNON_ISSUER` or installer SSO issuer outside `https://*.test` (`testIssuer`), and the private `-tags kyhosted` hosted build (`gate_hosted.go`, `hostedBuild = true`, `hosted.go`), which refuses every `KYDRIVE_TENANCY` but `multi` before reading anything else, accepts only exactly `https://id.krotri.app` or `https://id.staging.krotri.app` (`hostedIssuer`: no port, user info, path, query or fragment), and through `HostedCommand` refuses the single-tenant, local-account and directory commands. Both tags together do not compile. Single mode retains its existing key creation/loading behavior. The drive store records the mode (`drive.recordTenancy`).
- `KYDRIVE_PEOPLE_FOLDERS` (bool, default false, `Database.PeopleFolders`) lets people make people folders and add others; it needs multi mode. Existing folders go on without it. Not in the replica fingerprint: it is switched on replica by replica, once all run a release that has them (`TestPeopleFoldersNeedMultiTenancy`).
- `KY_ANDROID_ASSETLINKS_JSON` (`Server.AndroidAssetLinks`, unset by default, needs multi mode) is the Digital Asset Links list served at `/.well-known/assetlinks.json`. Setting it switches on phone sign-in (`internal/api/sso_native.go`). `validAssetLinks` refuses anything but a non-empty list of statements at startup (`TestAndroidAssetLinks`). Not in the replica fingerprint: it is set, and a signing key added, replica by replica. Set it only once every replica runs a release with drive schema 67, since an older one would treat a read-only link as an ordinary one.
- Hosted storage requires PostgreSQL, `KY_CELLS` (1–32 unique `^[a-z][a-z0-9-]{1,31}$` slugs), and `KYDRIVE_S3_ENDPOINT`, `_BUCKET`, `_ACCESS_KEY`, plus `_SECRET_KEY` or private `_SECRET_KEY_FILE`. `_REGION` defaults to `us-east-1`; `_PATH_STYLE` defaults true; `_PREFIX` (the app key prefix) defaults to `kydrive` and must be one segment, no slash, no `..`. Partial or invalid config fails closed, and conflicting secret sources fail without echoing their bytes. Single mode refuses these hosted settings; `KY_REGION` is retired. `docs/DEPLOYMENT.md` owns operations and the test-build restriction.
- `KYDRIVE_S3_HEDGE_DELAY` is hosted-only (default `800ms`, `0` disables). It tunes per-replica PUT timing, not the storage identity; keep it out of the replica fingerprint.
- `KYDRIVE_MAX_FILE_SIZE` (resumable upload size) defaults to `10GiB` and accepts a whole number of `MiB`, `GiB` or `TiB` from 1 MiB to 1 TiB; anything else fails startup naming the variable.
- `KYDRIVE_AUDIT_RETENTION` (Go duration, default 0 = keep for good, else at least 1h; `Drive.AuditRetention`) is how long `audit_records` and `drive_events` are kept. Keep it out of the replica fingerprint: it is changed replica by replica.
- `KYDRIVE_COMPLETION_CELL_LIMIT` (default 64, 1–10000), `KYDRIVE_COMPLETION_ORG_LIMIT` (default 4, 1–1000), and `KYDRIVE_COMPLETION_QUEUE_LIMIT` (default 32, 1–10000) tune upload completion admission per replica; out-of-range or unparseable values fail startup naming the variable. Keep them out of the replica fingerprint.

- `KY_READ_TIMEOUT` and `KY_WRITE_TIMEOUT` default to 5m and accept 15s–15m, supporting bounded streaming uploads. Production requires an explicit SCIM token when provisioning is enabled; SSO auto-provision defaults off. `KY_SCIM_ENABLED` defaults to true in single mode and false in multi mode, which has no inbound SCIM.

- `replica.go` fingerprints effective shared settings with product/field-separated HMAC-SHA256 under the retained deployment key. It includes key material, not secret-file paths; excludes host-local data, bind/pool/proxy/certificate paths and backup directories. `SESSION_TTL` names the fixed in-process setting, not a new environment variable. Unused legacy OIDC/SAML fields are not active integrations. It fingerprints `KY_CELLS` in sorted order and S3 endpoint, bucket, region and addressing mode; credentials are excluded so access-key rotation does not change the storage identity.

- Vault control-plane settings are both present or both absent. An absolute owner-only
  `KYDRIVE_VAULT_PUBLISHER_KEY_FILE` holds raw hybrid signing seeds.
  `KYDRIVE_VAULT_WITNESS_KEY` pins the independent witness public key in standard base64.
- `KYDRIVE_VAULT_DEPLOYMENT` (`vault.ValidDeployment`) and `KYDRIVE_VAULT_RESTORE_KEYS` (comma
  separated standard base64 hybridsig public keys, at most two, distinct from the publisher and
  witness keys) are set together and need the vault keys: the restore notice trust
  (`VaultConfig.NoticeTrust`). `KYDRIVE_VAULT_RESTART_REPORT_URL` (https; loopback HTTP in
  development) and its optional `KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE` (read through
  `applysetup.Secret`) name the fleet monitor's event log. `KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE` (at least 32
  bytes, needs the URL) keys the report's org tag; unset, `RestartReportOrgKey` derives it with
  HKDF-SHA256 from the deployment key under `kydrive:vault-restart-report:org-tag:v1`
  (`TestVaultRestartReportOrgKey`). The log is advisory: an install without
  the URL starts, multi-tenant included (`TestHostedVaultStartsWithoutRestartReportURL` in
  `gate_kye2e_test.go`). Replica checks
  fingerprint each only when set, the report URL but not its token (`TestVaultRestoreTrust`).
- `KYDRIVE_VAULT_GATEWAY_KEY` (standard base64 Ed25519 public key, needs the vault keys) is the
  vault gateway's relay admin key. It verifies the gateway's history reports; without it every
  vault edit relay check is refused. Replica checks do not fingerprint it yet.
- `KYDRIVE_VAULT_BROWSER_ORIGIN` enables vault browser staging when both vault keys are
  configured, in the `-tags kye2e` test build only (`vaultBrowserBuild` in the gate files);
  release builds refuse it with `KYDRIVE_VAULT_BROWSER_ORIGIN is not available in this release`
  (`vault_browser_test.go`). It takes one HTTPS origin separate from `KY_APP_URL`. Development admits loopback HTTP.
- `KYDRIVE_VAULT_WITNESS_URL` (needs both vault keys) is the witness's origin for the web vault
  relay: HTTPS, loopback HTTP only in development, no path, query or credentials
  (`httpsOrigin`, shared with the browser origin; `TestVaultWitnessURL`). It joins the replica
  fingerprint only when set, so existing records stay unchanged.
- `KYDRIVE_VAULT_SEEN_WITNESS_KEY` and `KYDRIVE_VAULT_SEEN_WITNESS_URL` (both or neither; need
  `KYDRIVE_VAULT_WITNESS_URL`) are the seen-heads witness (rollback spec §4.2) for the web
  client: a hybrid public key other than the feed witness's, and an origin checked like the
  witness URL and different from it (`TestVaultSeenWitness`). Optional: unset, the web client
  still reads the record live on every open (launch mode, no witness).
- `KYDRIVE_VAULT_WITNESS_PINS` (needs the witness URL) lists base64 SHA-256 digests of the witness
  TLS leaf's SubjectPublicKeyInfo for the server's own witness reads (`vault.WitnessGetter`: the
  self-check and the notice tool; `TestVaultWitnessPins`). The hosted build (`kyhosted`) with
  vault keys refuses to start without an https URL and pins in any `KY_ENV`
  (`TestHostedVaultRequiresWitnessPins`); only the non-hosted builds (release, e2e) are exempt.
  Pins need an https witness URL in every build: over HTTP (development's loopback) the TLS pin
  check never runs. Not in the replica fingerprint: only the elected
  worker and the operator CLI read the witness, and pins roll per replica. Pin the witness's
  TLS key, which its certificate renewal must reuse (or list the next key before rotating).
- `KYDRIVE_CRYPTPAD_ORIGIN` and `KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN` (needs both vault keys, and both
  must be set together) name CryptPad's exact main and sandbox origins (`ValidOrigin` /
  `CryptPadOrigins`: canonical HTTPS or loopback HTTP in development, host normalized to compressed
  lowercase IPv6 via `net/netip`, dotted-quad IPv4, or lowercase IDNA Lookup ASCII DNS with legacy
  numeric IPv4 forms, zone IDs, wildcards, semicolons, paths, queries and credentials refused,
  distinct from each other and from canonical `KY_APP_URL`; `TestCryptPadOrigins`,
  `TestCryptPadOriginsHostCanonicalization`). Both join the replica fingerprint only when set.
- `KYDRIVE_KEY_STEWARD` is unset or `off`. Any other value refuses startup ("the Enterprise Key
  Steward is not built"): a Steward-dependent configuration never runs without it
  (`TestKeyStewardRefusesToStart`).
  Startup refuses the same key in both roles. Replica checks fingerprint the two public keys.

## Verification
- `FuzzParseCells` and `FuzzParseTrustedProxies` check canonical round-trips and accepted-output invariants. CI’s existing `checks` job runs each for 10,000 inputs with two workers and retains crashers as an artifact; inputs over 4 KiB are outside this bounded harness.
- `go test -v ./internal/config/...`
- `scripts/check-test-build-tag.sh` (keeps `kye2e` and `kyhosted` inside the gate files, forbids build tags in release paths, runs `internal/config` under `-tags kye2e` and its `TestHostedBuild*` under `-tags kyhosted`, and checks both tags together fail to compile)
- `go test -v ./internal/auth/ -run TestClientIP` (the helper that consumes the allowlist)

## Child DOX Index
None.
