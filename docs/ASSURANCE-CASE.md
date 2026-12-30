# Assurance case

[Product overview](../README.md) · [Permissions](PERMISSIONS.md) · [Recovery and encryption](RECOVERY-AND-ENCRYPTION.md) · [Verifying releases](VERIFYING-RELEASES.md)

This is the argument that KyDrive meets its security requirements: what it protects, from whom,
where the trust boundaries are, and why the design and the code hold at each one. The detailed
contracts live in the AGENTS.md files of each package and in the topic guides; this page ties them
together and points at the evidence. Where a claim names code, the path is relative to the
repository root.

## What KyDrive must protect

KyDrive is the suite's file drive: personal and shared workspaces, sharing, versions and desktop
sync. WebDAV, app passwords, the MCP endpoint for AI agents and Euro-Office editing were removed
(whole-drive E2E decisions 3A, 5A and 10). Its security requirements:

1. **Only the right person or client gets in.** Passwords, second factors, sessions, device
   tokens and service tokens cannot be guessed, replayed or used outside the
   surface they were issued for.
2. **Every file operation is authorized against current grants.** A user, service or device
   reaches only the workspaces and items its grants allow at the moment of the
   request; administration does not bypass content grants.
3. **Stored files never run in the app's origin.** User content is served so that a browser will
   not execute it against KyDrive.
4. **File contents and names at rest stay secret** from someone who copies the data directory,
   when the deployment key is kept outside it.
5. **Directory changes take effect.** Disabling or deleting an account in KyIdentity ends its
   sessions, and resetting its second factor ends its sessions, device links and service tokens; old or forged directory events change nothing.
6. **Recovery restores a complete, consistent drive** from sealed metadata plus the bound bulk
   snapshot, and restored credentials are invalidated.

## Threat model

| Attacker | Can | Wants |
|---|---|---|
| Anonymous internet client | Send any request through the TLS proxy | Take over an account, guess passwords, exhaust resources |
| Signed-in user | Use their own session, upload any file | Read or change workspaces they hold no grant on, reach admin functions |
| Hostile web page in a user's browser | Make the browser send requests | Act through the user's session, or obtain a device credential |
| Uploaded file content | Be opened in the browser or previewed | Run script in KyDrive's origin |
| Holder of a leaked device or service token | Call the surface it was issued for | Use it on another surface or beyond its scope |
| Forged directory or editor traffic | Send webhook, SCIM or editor callback requests | Create or elevate accounts, inject a document version |
| Someone with a copy of the data directory or a backup | Read the database and blob files | Read files and names, recover credentials |

Out of scope: an attacker who runs code on the host, or who holds the data directory **and** the
deployment key (they are the server); and a malicious administrator. KyDrive is not end-to-end encrypted
([Encryption at rest](RECOVERY-AND-ENCRYPTION.md#encryption-at-rest)).

## Trust boundaries

1. **Browser → TLS proxy → KyDrive.** KyDrive serves HTTP behind a proxy. `auth.ClientIP` honours
   `X-Forwarded-For` only from peers in `KY_TRUSTED_PROXIES` and ignores `X-Real-IP`; rate limits
   and session binding both use it (`internal/auth`).
2. **Credential surfaces.** Session cookies authenticate the web app; device tokens (`kyd_`) and
   service tokens only `/api/drive/*`; nothing reads HTTP Basic credentials. A device that enrolled a P-256 key when it linked must sign every request (method, URI,
   state-changing headers, body digest, date, nonce), so its token alone authorises nothing and a
   captured request cannot be replayed (`internal/api/devicesig.go`). A pinning app learns the
   server's Ed25519 identity key over its pinned link and repins after a certificate renewal only
   to a leaf that key signed for this host (`GET /api/devices/tls-pin`, `internal/api/tls_pin.go`),
   so an interceptor holding a certificate the device trusts cannot take over the pin.
3. **KyIdentity → KyDrive.** OIDC sign-in with PKCE `S256` and verified ID tokens; SCIM with a
   bearer token; a directory webhook that must carry a valid `syncauth` HMAC-SHA256 signature
   over its timestamp, event type, event ID and body, with the timestamp within five minutes,
   before anything is parsed further, and that applies an event only when its revision is newer; back-channel logout tokens verified
   like ID tokens plus the logout-token claims (`internal/sso`, `internal/scim`).
   Outbound, the app rail asks KyIdentity `/api/suite/apps` with the KyDrive client credentials
   (`ky-primitives/suitedir`: HTTPS or loopback issuer, redirects refused, body capped); entries need an HTTPS
   URL, and the browser renders them as plain links, never markup (`internal/api/suite_apps.go`).
   Self-hosted sign-in uses the same credentials and transport constraints for
   `/api/suite/email-domains` (`internal/api/suite_domains.go`). This request carries no
   user input. Domains select a sign-in screen, not an account, and never replace verification
   of the OIDC token or its subject.
4. **KyDrive → KyRecovery and the bulk repository.** Capsules are sealed with
   `ky-primitives/recoveryclient`; a private-network KyRecovery URL is refused unless
   `KY_BACKUP_ALLOW_PRIVATE_RECOVERY` is set (`internal/api/backup_handlers.go`). Bulk-repository
   credentials reach only the restic child process.
5. **KyDrive → its data directory.** Blobs and file and folder names are sealed
   under keys derived from the deployment key before they are written.
6. **Other suite apps → KyDrive.** The browser picker is removed (whole-drive E2E 6,
   [SUITE.md](SUITE.md)). Server to server, KyPost's signed routes
   (syncauth v1 under the pair secret, replay guard) act through a peer context that holds no
   rank and admits only the operations listed in `internal/drive/access.go` ([KYPOST.md](KYPOST.md)).

## Secure design principles applied

- **Least privilege.** Each token type works on one surface; a service token reaches one
  workspace and a device token only syncs. The container drops all
  capabilities, forbids privilege escalation and runs read-only as uid 1000 (`Dockerfile`,
  `docker-compose.yml`).
- **Fail-safe defaults.** Privileged routes are registered wrapped in `s.requireAdmin` in one place;
  CORS allows only the exact `KY_APP_URL` origin and never `*`. Subcommands refuse a missing key or
  database rather than create one.
- **Complete mediation.** Current user status and group memberships are read on every operation,
  inside the drive store's own transactions (`internal/drive`).
- **Economy of mechanism.** One HKDF-SHA256 key derivation and one AES-256-GCM helper
  (`internal/crypto`); OIDC and OAuth come from `coreos/go-oidc` and `golang.org/x/oauth2`, SCIM
  parsing from `elimity-com/scim`, passwords from `ky-primitives/password`.
- **Separation of privilege.** Two-factor sign-in is enforced by KyIdentity, not KyDrive; administration of
  workspaces does not grant read access to their content.
- **Open design.** Only published algorithms: AES-256-GCM, HKDF-SHA256, HMAC-SHA256, SHA-256, Ed25519,
  Argon2id through `ky-primitives/password`, OIDC with PKCE.
- **Psychological acceptability.** Startup and the Recovery screen warn when the deployment key
  lives in the data directory; the Share dialog names who gets access and at what role.

## Common weaknesses and how they are countered

| Weakness | Counter | Where |
|---|---|---|
| Broken authentication, credential stuffing | Passwords of at least 12 characters, hashed by `ky-primitives/password`; per-client and per-account limits (10 per 15 minutes for one username from one client, an IPv6 one by its /64, answered like a wrong password so nobody can lock the owner out from elsewhere; a multi-tenant server has no passwords); one answer for unknown, inactive and wrong-password attempts | `internal/auth/policy.go`, `internal/api/auth_handlers.go` |
| Rate-limit allowlist abused or mistyped | Office networks (`KY_RATE_LIMIT_EXEMPT_NETWORKS` plus the admin setting) skip only the per-address sign-in, step-up and password-change windows; per-account windows, the CAPTCHA and every other limit still run. The match uses `ClientIP`, so an untrusted peer's `X-Forwarded-For` claims nothing. Ranges broader than /16 or /48 and loopback are refused; only administrators change the list and each change is audited. Listed networks share one office budget per limit (200 a minute), then meet the per-address window, so office traffic cannot mint enough account keys to evict live account windows; per-account windows are reserved before verification | `internal/api/settings_handlers.go`, `internal/api/exempt_networks_test.go`, `ky-primitives/netallow` |
| Someone gets into a hosted server past KyIdentity, or becomes an administrator without its word | Passwords don't exist there: sign-in, change, confirmation and the CAPTCHA behind them answer 404 before the body is read, no local account is created, and a start disables any that is left. The administrator role comes only from a verified ID token of the staff organization with `kydrive.admin`, at every sign-in and confirmation, and every administrator's change needs a confirmation from the last five minutes. What stays open: a session can read the administrator pages after the role is taken away until the next of these, at most 24 hours | `internal/api/auth_handlers.go`, `internal/api/sso_handlers.go`, `TestHostedHasNoPasswords`, `TestOnlyStaffWithTheRoleAdminister`, `TestLosingTheRoleEndsItInOpenSessions`, `TestAdministratorChangesNeedAConfirmation`, `TestMultiTenantStartEndsLocalAccounts` |
| A hosted administrator carries every organization's data away as a backup capsule | The capsule routes are refused before step-up, the scheduler doesn't start, and the capsule commands aren't in the hosted build | `internal/api/backup_handlers.go`, `internal/config/hosted.go`, `TestEmptyCellGetsItsAdministratorFromKyIdentity`, `TestMultiTenantServerHasNoBackupSchedule` |
| Undersized signing and verification keys | Session and webhook HMAC secrets need 16 bytes, the deployment key exactly 32; OIDC JWKS RSA keys need 2048 bits; `GODEBUG=fips140=on` limits outbound TLS chains to RSA-2048+/P-256+ | `internal/config/key_strength_test.go`, `internal/sso/strong_crypto_test.go`, [STRONG-CRYPTO.md](STRONG-CRYPTO.md) |
| Restricted export login used for ordinary access | A verified `export_only` ID-token claim issues a distinct, one-hour session only for an existing same-org active member in a fresh, enabled org that is `deletion_scheduled`, or `suspended` while KyIdentity's signed list allows the export. Authentication permits only the personal export, the list of the member's workspaces, self, logout and linking one kind of device, a vault browser; the archive selects only My files, with trash and every retained version, without a client-selected org/workspace. That browser is marked in its own row, may use only the vault routes that change nothing (the store's write methods refuse it too), reads what the member's role allows, is the only one of its sign-in, and works only while the session's row exists and the org may export: never as an ordinary device, also when the org becomes active again. It opens files with the member's own key and checks the feed and the rollback record as always, but signs, cancels, records and pins nothing (a read-only device). A witness route takes a POST from it: only receipts this server signed, which only move a log forward. Ordinary credential and content checks still require active orgs. Logout, erasure, expiry or a lifecycle change stop the export | `internal/auth/session.go`, `internal/api/export.go`, `internal/drive/export.go`, `internal/drive/devices.go` (`DeviceAuth`), `TestExportOnlyBrowserReadsEncryptedFiles`, `TestExportOnlyBrowserRoutes`, `TestExportOnlyBrowserLinks`, `TestExportOnlyCallerWritesNoVault`, `TestReadOnlyDevice`, `TestExportOnlySessionAndPersonalArchive`, `TestExportOnlyAdmissionAndLifecycle`, `TestSingleTenantIgnoresExportOnlyClaim` |
| Session theft from storage | Only the SHA-256 of the session token is stored; cookies are `HttpOnly`, `SameSite=Lax`, `__Host-` prefixed with `Secure` | `internal/auth/session.go`, `internal/store/sqlstore.go` |
| CSRF | Token is `HMAC-SHA256(session secret, "ky-csrf:" + session token)`, recomputed on each check, so a planted cookie is worthless; `TestCSRFTokenIsBoundToTheSession`, `TestCrossSiteWritesAreRefused` | `internal/auth/session.go` (`ValidateCSRF`), `internal/api/hardening_test.go` |
| Cross-origin data theft | CORS reflects only the configured origin; `TestCORSNeverGrantsAnotherOrigin` walks the source | `internal/api/server.go`, `internal/api/browser_origin_test.go` |
| Broken access control | Admin routes wrapped in `requireAdmin` and pinned by `TestPrivilegedEndpointsRequireAdmin`; drive operations authorize against live grants | `internal/api/server.go`, `internal/api/authz_test.go`, `internal/drive` |
| Stored XSS through uploaded files | Downloads are `attachment`; the app CSP has `script-src 'self'` (hash-only on release HTML) and `frame-ancestors 'none'`, and admits only exact configured CryptPad main/sandbox origins to `frame-src`/`connect-src` on app routes (never wildcards, never guest/public pages); no `dangerouslySetInnerHTML` in `web/src` | `internal/api/drive_handlers.go`, `internal/api/server.go`, `web/embed.go`, `internal/api/csp_test.go` |
| Path traversal | Disk paths are generated blob IDs, never user filenames. Download all my files makes every path from names that passed one rule (no separators, no `..`, no reserved names) and writes only into the folder or zip file the user chose | `internal/drive`, `web/src/vault/export.ts` (`safeName`) |
| A kept keyring key outlives a sign-out, or a stolen cookie swaps the wrapped key | A hosted browser keeps its non-extractable key past the sign-in only if the server recorded that the sign-in ran out, or that a signed logout token said KyIdentity was restored (`ky_restored`), for at most 7 days from that end; any other end deletes it. The cookie that asks for that record opens no route. The key opens the same account's own envelopes after a new sign-in and seals nothing. Replacing the stored envelope needs session, CSRF, the linked browser's signature and a single-use confirmation at KyIdentity, and changes no key. Limits: a closed browser deletes the key, also after a logout, only at its next page load, and script on this origin could use it until then | `internal/store/sqlstore.go`, `internal/api/vault_recovery.go`, `web/src/vault/keyring.ts`, `internal/api/session_ends_test.go`, `keyring.test.tsx` |
| A stolen cookie installs a key or links a vault browser, or a hostile server reads the app subkey | A hosted sign-in carries the browser's X-Wing public key by POST; KyIdentity seals the subkey into the URL fragment, which no server sees, and this server holds only a 60-second single-use binding. A vault-browser link skips step-up only once, within 60 seconds of a claimed binding whose ID-token `keyring_handoff.delivered` KyIdentity set from its own evidence (a device capability), never from the browser; every other step-up route and platform keeps its check. With no key the page stays locked and writes nothing. The subkey is cached as a non-extractable `CryptoKey`; the vault key and recovery identity are stored only as `keyring/1` envelopes under it | `internal/api/sso_keyring.go`, `internal/store/sqlstore.go`, `web/src/vault/keyring.ts`, `TestKeyringApproveFlag`, `TestKeyringBinding`, `TestKeyringStartHardening`, `TestKeyringBindingClaimAndApproveWindow`, `keyring.test.tsx` |
| Public links probed, abused for hosting or used after revocation | Anonymous routes read no session and answer one 404 for any unknown, malformed, expired, revoked, exhausted or over-bandwidth link; IDs are 128 random bits; 60 requests a minute per client; `noindex`, `no-store`, `no-referrer`. The server holds only ciphertext and limits (30 days, 100 downloads, 20 GB a month per account, hosted warm-up after the first payment, fail closed). Creation needs a fresh step-up; deactivation revokes the account's links, a changed password doesn't. Staff takedowns and strikes are `orgAdmin`, org-bound and audited with the notice ID. The key and the name live only in the browser: the link is `/s/#<id>.<key>`, the share page clears the fragment before any request and sends only the ID, and a download is saved only after age authenticated all of it | `internal/api/public_links.go`, `internal/drive/publiclinks.go`, `pkg/vaultclient/link.go`, `web/src/pages/SharePage.tsx`, `web/src/vault/links.ts`, [PUBLIC-LINKS.md](PUBLIC-LINKS.md), `TestPublicLinkRoutes`, `TestPublicLinkLimits`, `TestPublicLinkStaffOnly`, `TestLinkOpenRefuses`, `links.test.tsx`, `web/browser/vault.spec.mjs` |
| SQL injection | `database/sql` with parameters; formatted statements are the PostgreSQL migration lock, built from a constant, and `migrate-postgres`, whose table and column names come from `migrationTables` and the database catalogue and are quoted | `internal/store/migrations/migrations.go`, `internal/store/migrate_postgres.go` |
| Session outliving its identity-provider login | Back-channel logout token verified (signature, issuer, audience, expiry, `iat`, logout event, no nonce, `logout+jwt` when typed) before ending every session of its `sid`, or of its subject issued before it; the `sid` or the subject's cutoff is fenced so an in-flight callback cannot revive it; SSO sessions and MFA challenges from before the upgrade, which carry no such binding, are ended once by the migration | `internal/sso/backchannel.go`, `internal/store/sqlstore.go`, `internal/drive/sessions.go`, `TestVerifyLogoutToken`, `TestBackchannelLogoutEndsTheSSOLogin`, `TestBackchannelLogoutRevokesEditorsOfPrunedSessions`, `TestBackchannelMigrationEndsUnboundSSOLogins`, `TestLoginSchemaRevokesUnboundDirectoryEditors`; linked devices and service tokens end only with a sign-out everywhere, one being made at that moment included: `TestEndLinkedDevices`, `TestSignOutEverywhereRevokesServiceTokens`, `TestSignOutEverywhereMeetsAnOpenGrant`, `TestDeviceLogoutStaysInItsOrg` |
| Forged directory events | `syncauth` HMAC-SHA256 over timestamp, event type, event ID and body, checked in constant time before parsing; five-minute window; events no newer than the account's revision ignored; payload roles ignored | `internal/sso/kysignon.go`, ky-primitives `syncauth` |
| SSRF through the recovery URL | `recoveryclient.ValidateURL` refuses private destinations unless explicitly allowed | `internal/api/backup_handlers.go` |
| Replica startup creates incompatible local keys | Multi-mode config requires the retained environment deployment key and an existing private external device seed; resolved ancestry and local-copy checks precede key loading. Missing/corrupt keys are never minted or replaced. Multi startup remains refused pending other gates; single mode is unchanged | `internal/config/replica_keys.go`, `internal/config/replica_keys_test.go` |
| Secrets and files at rest | Blobs: age v1 streaming encryption (random file key, 64 KiB authenticated chunks) with the file key wrapped under HKDF of the deployment key, bound to the blob ID (KYB2; KYB1 read until migrated); names AES-GCM with the row as AAD | `internal/drive/sealed.go`, `internal/drive/names.go` |
| Vulnerable dependencies | Dependabot; `npm audit --audit-level=high` in CI; OSV ignore list with reasons; dependency releases ship daily | `.github/`, `osv-scanner.toml` |
| Supply-chain tampering | Actions and base images pinned by digest; release images carry build provenance verified before `:stable` moves; the binary rebuilds to the same bytes | [VERIFYING-RELEASES.md](VERIFYING-RELEASES.md) |

## Residual risk

- **The deployment key defaults to `data/encryption.key`.** Encryption at rest protects a copied
  data directory only when the key is moved out (`KY_ENCRYPTION_KEY`); startup and the Recovery
  screen warn.
- **Not end-to-end yet.** The server and its operator read plaintext outside vaults. Workspace, group and
  service-token names are stored in plaintext; backups taken before name encryption hold plaintext
  names.
- **Rate limits, proof-of-work spent salts and device nonces are process-local** (single-instance
  server); a restart forgets nonces, which the five-minute date window bounds.
- **Linking is trust on first use:** whoever redeems the two-minute code enrols the key. Signing stops a stolen token, not an interceptor reading or
  changing file bytes in transit. The key signs without the user present, so background sync
  works. TLS leaf pinning with signed rollover is server-side only: no released client pins yet,
  and the QR link does not carry a pin, so the first link is still trust on first use.
- **`KYDRIVE_TLS_PIN_PROBE=true` signs the leaf a probe of `KY_APP_URL` reaches** (opt-in, off by
  default, for a front with no certificate to mount, such as Cloudflare Tunnel; owner decision
  2026-11-16). Someone who controls the server's own outbound path and holds a hostname-valid
  certificate both the server and the devices trust then gets that certificate's key signed, and
  pinning devices accept it. Without it the server signs only `KYDRIVE_TLS_CERT_FILE`, or nothing
  (503).
- **The TLS pin identity key lives in the data directory by default** and in every backup. Anyone
  who copies it can sign a pin for their own leaf; they still need a certificate the device's
  system trust accepts and a position on the network.
- **No govulncheck in CI.** Known Go vulnerabilities are caught by Dependabot alerts, not by a
  reachability scan on each pull request.
- **No independent security audit** has been done.

## Evidence

- **Tests:** the security tests named above, the whole Go suite under the race detector, Vitest and
  Playwright browser tests, and the deploy rendering tests, on every push to `master` and pull request (`race`, `fips` and
  `checks` jobs, gated by `test`). Restic-backed tests run in CI, which installs restic.
- **Static analysis:** `go vet` and `tsc -b` (strict TypeScript) on every push to `master` and pull request,
  and GitHub CodeQL (default setup, configured in the repository settings rather than a workflow
  file) for Go, JavaScript/TypeScript, Python and Actions.
- **Dynamic analysis:** the race detector on the full suite, the binary smoke test
  (`scripts/smoke-test.sh`) and Playwright against the built server.
- **Releases:** attested images and a repeatable binary ([VERIFYING-RELEASES.md](VERIFYING-RELEASES.md)).

This case is updated when a trust boundary or a security requirement changes. A pull request that
moves one must update this page in the same change.


## Replica configuration groundwork

Multi-mode PostgreSQL startup checks shared configuration before bootstrap (`cmd/server/replica.go`).
`internal/config/replica.go` stores field-separated keyed checks,
so copying the database alone cannot guess low-entropy configuration values. Independent
first starts and acceptance serialize on the settings row; acceptance and its names-only
audit commit together (`internal/store/replica.go`). Malformed records and immutable key or
tenancy identity changes fail closed. Bulk settings omit the record and restore reset drops it.
`TestReplicaConfigAtomic` exercises real independent PostgreSQL pools, mismatched first
starts, old-replica refusal, upgrade fields and audit rollback. Single-mode tests require no
coordination state. This groundwork does not establish replica/hosted readiness; provider durability, object-store restore, failover/load and full acceptance remain required.


The R3 session-lock boundary (`internal/store/replica_lock.go`) keeps named ownership
on a reserved PostgreSQL session, never a pooled connection after return. A one-second
probe cancels work on session loss; voluntary release waits for the callback to finish.
Real independent-pool tests cover contention, distinct names, error/panic cleanup,
backend termination, cancellation and takeover. The method refuses single mode. `cmd/server`
`startJobs` runs every background job only on the `scheduled-worker` holder, and
`backup.OneRun` puts deposits under `backup-run` (a multi-tenant server makes none); two-replica
tests on one PostgreSQL database (`TestOneReplicaRunsTheJobs`,
`TestDepositWaitsForOtherReplicasBackup`) cover exclusion, takeover after backend termination and refusal. This is still not
exactly-once execution or fencing of an external write already in flight, and startup
qualification remains required.


A hosted drive does not start the suite-group poller. When it runs, the elected bulk poller holds unapplied snapshots and subjects not yet
provisioned as private database state. The org mirror must admit the org and the local
account must be active, ordinary and in that org before reconciliation can grant access.
The mirror discards cached data for foreign cells, and erasure discards pending subjects.
A failed fetch never applies staged access; previously applied memberships can remain
until KyIdentity and Drive reconcile. See [suite groups](SUITE.md#multi-tenant-polling).

## Hosted object and index boundary

Test-build hosted storage selects `<KYDRIVE_S3_PREFIX>/cells/<home_region>/orgs/<org_id>/` from the immutable
directory home and registered org. Blob, cache and segment sealing uses that org's data key.
Both desktop identity endpoints report exact issuer/subject and the stored org; usernames
and local IDs never substitute for the OIDC tuple.

Each hosted index is one immutable AES-256-GCM snapshot under an org-derived key. AAD binds
org, object UUID and pointer version, so moving or replaying ciphertext at a different
committed version fails authentication. Queue generations and a serving-state check are in
the pointer CAS transaction. Readers own separate in-memory SQLite connections; host disk
contains sealed drafts/ciphertext only. The queue and pointer contain opaque IDs, not terms.
Erasure fences publishers, removes their rows and destroys the key. It then hides every
current object under the org prefix with plain deletes (delete markers). The hosted app key
may not delete object versions (ky-kubernetes `docs/HOSTED-BACKUPS.md`), so the hidden
versions stay, sealed under the destroyed key, until the bucket lifecycle expires them 32 days
later. A storage failure never holds back the rows, the key or `purged=1`: the purge records no
storage estimate and retries the objects on later passes. Platform staff read
`GET /api/drive/erasure-status`. Its `storage_erasure_due_at` is a conditional lifecycle
estimate, never a deletion receipt or a latest deletion time: it assumes the bucket lifecycle
rule and that the provider commits no write after KyDrive gave up on it, which KyDrive
records, reconciles and rechecks but cannot prove (DEPLOYMENT.md) (`TestHostedOrgPurgeUnderHostedBucketPolicy`, which runs behind a proxy that
denies version deletes). Provider-managed backup copies remain outside application authority
and require provider policy.

`TestHosted*` uses CI's signature-checking S3 fixture and PostgreSQL for replica reads,
cell/org separation, queue/CAS races, replay refusal, failed publishes and erasure. These
checks do not qualify a production provider, load, desktop packaging or hosted Office.


## Vault catalogue and witness

Signed linked devices can opt into the vault control plane. An active vault manager signs
membership and generation updates, and KyDrive authorizes and commits them together. KyDrive
signs an opaque receipt after the commit. An independently administered HTTPS witness pins
that publisher key, stores a monotonic head in its own database, and signs a fresh checkpoint
of that head. KyDrive checks the witness signature against the precise current head and active
membership. During restore, a fresh exact terminal record can authorize staging by a
later-joining member. Public recovery proofs verify historical pin changes from the
previously pinned account key under the recovery era rules. Live access uses the restored
head until replay validates and installs the witnessed head. Public proofs create no
account or recovery state. On a multi-tenant server that head opens no content: the vault stays
closed for reading until its members and files are confirmed, because the restored list may be
older than a removal (`docs/VAULT-INTEGRATION.md`, "After a capsule restore"). A hosted database
restored in place is reset by `fence-restored-database` before a server runs on it; that order is
the operator's (`docs/RESTORE.md`).

A publisher can withhold receipts or submit unusable hashes to the witness. This can interrupt
service. A trusted client must verify the signed log against pinned member keys before it
relies on a checkpoint. The witness refuses to start on a database older than its marker,
kept on its own volume outside the database and its backups, until the operator accepts the
restore; the marker never goes down, and a restore that may have lost heads stamps every later
checkpoint, after which KyDrive reopens a vault it restored too only on a manager's
confirmation. Devices pin the newest head they verified and refuse a shorter or forked log.
Every member device that did not open the vault after a revocation, not only a new device,
accepts KyDrive and the witness rolling back together, and the web vault, whose code KyDrive
serves, cannot defend against KyDrive at all. The tree and its file versions are a witnessed feed log too: devices
pin its head and refuse a feed older than the pin or the witness, and a restore that lost
feed entries reopens only on a manager's signed restart (`internal/vault/feed.go`,
`pkg/vaultclient/feed.go`). A browser may store the feed it verified, sealed with the account's own
key: a later check then takes the signatures as verified and everything else as before, and shows
nothing without the witness's current checkpoint (`pkg/vaultclient/stored.go`). Until that browser
reads the whole feed again it does not notice that the server changed an entry it already holds;
what it shows stays what it verified. Native pin adoption, for membership and the feed, is an open
release gate (`docs/superpowers/specs/2026-12-06-vault-witness-rollback.md`). Signed revision manifests bind the ciphertext digest and file revision
to the exact vault head. A signed binding reserves fresh rooms and wraps each capability
to its member and reserves the exact encrypted blob IDs. The staging gateway verifies
the active binding and device before each WebSocket frame and blob request. Its fixed
history and file allowlists leave raw relay paths on the isolated network. Renewal preserves
the active socket's binding, device, user and role. Scoped checkpoint uploads require edit
permission and a signed reservation. KyDrive reserves the declared bytes against vault and
organization storage limits before streaming, and rechecks the grant before publishing.

The staging browser is a vault-only signed device. KyDrive links it with PKCE and grants
cookie-free CORS on the vault API to one configured origin. The separate vault and
CryptPad asset publishers can change the code that handles keys or document contents.
The site is a disposable staging fixture. Under Q13, release clients obtain decryption
and editor code from signed native apps or a signed browser extension. See the
[browser extension design](superpowers/specs/2026-11-28-vault-browser-extension.md).
See [Vault integration](VAULT-INTEGRATION.md).

## KyVerify web release boundary

The static frontend build binds release HTML, scripts, styles and fonts to SHA-384 digests and
serves the script hashes as the browser's Content Security Policy. Each entry names exactly
one integrity-tagged module; inline scripts, WebAssembly compilation and workers are denied.
The manifest must match a clean independent rebuild before the owner signs it offline. The
running server alone is not a source of release trust: it can change both the response body
and its headers. The independently signed, logged envelope and the browser extension's
verification gates are separate from this build (see [Verifying releases](VERIFYING-RELEASES.md)).
