# Security Policy

KyDrive is a general drive backend for suite applications. Applications use authenticated service APIs for file access; KyIdentity owns people and groups while KyDrive owns workspace permissions.

## Reporting vulnerabilities

Report security vulnerabilities privately through GitHub Security Advisories:
<https://github.com/Busnes-app/kydrive-server/security/advisories>. Do not open a public issue.
Include the affected area, reproduction steps, impact, and affected versions.
We aim to acknowledge reports within two business days and will coordinate a fix
and disclosure.

## Trust boundaries and limitations

- The server stores file contents and metadata; keep the data volume, database, and backups private.
- Access is per-identity and per-workspace. Personal workspaces are private to their account; group workspaces are scoped to the group.
- The hosted suite-group worker stages directory data before applying it. Pending grants
  are tenant-scoped; existing membership can remain during a directory outage. See
  [the bulk feed contract](docs/SUITE.md#multi-tenant-polling).
- Service API tokens are credentials for the calling application; scope them to what that application needs and never log them.
- The opt-in vault catalogue uses signed device requests and an independently administered
  checkpoint witness. Trusted clients must pin both member and witness keys. A copied or
  older witness database cannot serve as the latest witnessed state. See
  [Vault integration](docs/VAULT-INTEGRATION.md).
- The separate-origin vault browser is a staging fixture for disposable data. Its
  origin publisher controls the code that handles browser keys. Q13 requires signed
  native packages and a signed extension for user-facing decryption.
- The browser's hash-only CSP and script integrity attributes constrain a genuine web build.
  The running server can still change both content and headers. KyVerify needs an independently
  rebuilt, signed and publicly logged release; the unsigned build manifest is not a trust root.
  See [Verifying releases](docs/VERIFYING-RELEASES.md#rebuild-the-kyverify-web-manifest).
- Deactivating an identity in KyIdentity must remove its access; group-owned content remains after a member leaves.
- KyPost ([docs/KYPOST.md](docs/KYPOST.md)). Whoever holds the KyDrive–KyPost pair secret
  (a compromised KyPost) can, for any active everyday account whose KyPost switch is on: add
  new files (within quota, `KYDRIVE_MAX_FILE_SIZE` and 8 live tickets) to that person's
  `Mail attachments` folder, and read that person's free quota. It cannot read any file, nor
  list, download, move, trash, purge or replace any file, share, make any link, mint
  credentials or editor sessions, change the switch, or reach shared workspaces or other
  folders; the peer context in `internal/drive/access.go` refuses all of it, so a bug in a
  route cannot widen it. Its link and fetch routes are removed (whole-drive E2E decision 6,
  OQ4 (a)). Turning the switch off
  stops it for that person at once, unpairing in KyIdentity (or removing the environment
  variables) stops it for everyone within the hourly refresh; rotate the pair secret in
  KyIdentity after a compromise. Upload tickets are 15-minute single-file credentials carried in
  a URL path: keep `/api/suite/upload/` out of reverse-proxy access logs. KyDrive itself logs no
  request URLs.

## Two-factor sign-in

Two-factor sign-in is provided by KyIdentity sign-in; KyDrive has no local two-factor. Local
password accounts sign in with their password on self-hosted installs. Hosted customers must use
KyIdentity. During a KyIdentity outage, active local staff administrators can sign in through the
rate-limited password API, which requires a recovery audit entry before issuing a session. The
hosted web UI offers no password sign-in. TOTP secrets and recovery codes stored by earlier
releases stay in the database, sealed and unused.

## Key strength and TLS

[docs/STRONG-CRYPTO.md](docs/STRONG-CRYPTO.md) lists every key KyDrive generates or
accepts, the minimums it enforces, and the optional `GODEBUG=fips140=on` profile that
limits its outbound TLS to strong certificate keys. Startup refuses a `KY_SESSION_SECRET`
or `KY_KYSIGNON_HMAC_SECRET` shorter than 16 bytes; replace only that value. Sign-in
refuses an OIDC provider publishing an RSA key below 2048 bits until the provider rotates it.

## Deployment requirements

- Run behind authenticated HTTPS; never add a default that downgrades to cleartext.
- Keep the data volume, database, and backups private; stop the server before copying the data directory.
- Configure quotas and rate limits for uploads, downloads, and auth endpoints.
- Hosted S3 hedges replay only sealed blobs under fresh keys. A provider may commit a
  cancelled PUT; retain and expire the extra encrypted version under the
  [bucket lifecycle policy](docs/DEPLOYMENT.md#hosted-object-storage-and-cells-end-to-end-test-builds-only).

## Security-sensitive changes

Changes to authentication, workspace authorization, sharing, service tokens, trash/versioning, quotas, or logging require tests for both the expected path and the relevant
failure or attack path, plus a description of the trust boundary in the pull
request.

## Related documents

- [CONTRIBUTING.md](CONTRIBUTING.md) — contribution and review requirements
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) — community expectations
- [README.md](README.md) — what this project is and how to run it
- [docs/STRONG-CRYPTO.md](docs/STRONG-CRYPTO.md) — key-size rules and the strong-key TLS profile

