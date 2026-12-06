
# DOX framework

- DOX is highly performant AGENTS.md hierarchy installed here
- Agent must follow DOX instructions across any edits

## Core Contract

- AGENTS.md files are binding work contracts for their subtrees
- Work products, source materials, instructions, records, assets, and durable docs must stay understandable from the nearest applicable AGENTS.md plus every parent AGENTS.md above it

## Read Before Editing

1. Read the root AGENTS.md
2. Identify every file or folder you expect to touch
3. Walk from the repository root to each target path
4. Read every AGENTS.md found along each route
5. If a parent AGENTS.md lists a child AGENTS.md whose scope contains the path, read that child and continue from there
6. Use the nearest AGENTS.md as the local contract and parent docs for repo-wide rules
7. If docs conflict, the closer doc controls local work details, but no child doc may weaken DOX

Do not rely on memory. Re-read the applicable DOX chain in the current session before editing.

## Update After Editing

Every meaningful change requires a DOX pass before the task is done.

Update the closest owning AGENTS.md when a change affects:

- purpose, scope, ownership, or responsibilities
- durable structure, contracts, workflows, or operating rules
- required inputs, outputs, permissions, constraints, side effects, or artifacts
- user preferences about behavior, communication, process, organization, or quality
- AGENTS.md creation, deletion, move, rename, or index contents

Update parent docs when parent-level structure, ownership, workflow, or child index changes. Update child docs when parent changes alter local rules. Remove stale or contradictory text immediately. Small edits that do not change behavior or contracts may leave docs unchanged, but the DOX pass still must happen.

## Hierarchy

- Root AGENTS.md is the DOX rail: project-wide instructions, global preferences, durable workflow rules, and the top-level Child DOX Index
- Child AGENTS.md files own domain-specific instructions and their own Child DOX Index
- Each parent explains what its direct children cover and what stays owned by the parent
- The closer a doc is to the work, the more specific and practical it must be

## Child Doc Shape

- Create a child AGENTS.md when a folder becomes a durable boundary with its own purpose, rules, responsibilities, workflow, materials, or quality standards
- Work Guidance must reflect the current standards of the project or user instructions; if there are no specific standards or instructions yet, leave it empty
- Verification must reflect an existing check; if no verification framework exists yet, leave it empty and update it when one exists

Default section order:
- Purpose
- Ownership
- Local Contracts
- Work Guidance
- Verification
- Child DOX Index

## Style

- Keep docs concise, current, and operational
- Document stable contracts, not diary entries
- Put broad rules in parent docs and concrete details in child docs
- Prefer direct bullets with explicit names
- Do not duplicate rules across many files unless each scope needs a local version
- Delete stale notes instead of explaining history
- Trim obvious statements, repeated rules, misplaced detail, and warnings for risks that no longer exist

## Closeout

1. Re-check changed paths against the DOX chain
2. Update nearest owning docs and any affected parents or children
3. Refresh every affected Child DOX Index
4. Remove stale or contradictory text
5. Run existing verification when relevant
6. Report any docs intentionally left unchanged and why

## Purpose
KyDrive is the suite's general drive backend. KyIdentity owns people/groups; KyDrive owns workspace permissions. Private deployment hosts and credentials stay out of public docs. Preserve existing suite data/services and verify production gates before rollout.

## Ownership
Root owns product identity, CLI lifecycle, Compose/Docker packaging, shared verification, operator documentation and `CHANGELOG.md` (interface and behaviour changes, newest under `Unreleased`). Domain packages own contracts in the Child DOX Index.

## Local Contracts
- `apply-setup` is the installer boundary: bounded private bundle, capabilities, read-only check and explicit graceful restart. A private data-directory Unix socket reaches the running server. New directory identities and settings are audited and owned by stable setup ID; existing accounts are never adopted. See `docs/INSTALLER-SETUP.md` for supported fields and remaining setup gates. CLI `deposit`, `export-capsule` and `backup-drill` apply the stored installer configuration as the server does (`openExisting`), so their capsules carry installer-supplied secrets.
- `apply-setup --stage` prepares immutable secret-free metadata at
  `<KY_DATA_DIR>/installer/<setup UUID>/setup.json` through shared `applysetup` authority.
  It requires protected data-directory ancestry; check creates nothing. Preparation
  requires native SCIM references for SSO and creates no credentials, identities or settings.
- Replica configuration groundwork is multi-tenant PostgreSQL only: startup compares private keyed field checks before activating served cells or bootstrap; `accept-replica-config` uses existing keys and effective installer config, committing changes with its audit. Deployment/device keys, tenancy and staff org cannot be accepted as rotations. Single mode records nothing. `docs/DEPLOYMENT.md` owns the workflow and outstanding shared-storage/startup gates.
- Immutable filesystem blobs; target linux/amd64. SQLite (one writer) is the default database. The drive also opens on PostgreSQL (tenancy R1); single-tenant PostgreSQL has no backups yet, and multi-tenant deposits snapshot it into the capsule's SQLite member (R3, `docs/RESTORE.md`); multi-tenant mode will require it. `migrate-postgres` copies a SQLite install into it; a new table goes in `migrationTables` (`internal/store/migrate_postgres.go`).
- Blobs are encrypted at rest under the deployment key (`internal/drive`); on a multi-tenant install, blobs, caches, staging and names are sealed under per-org data keys wrapped under it instead (D14), and the org purge destroys the org's key. This protects a stolen disk or copied data directory only when the key lives outside it (`KY_ENCRYPTION_KEY`); startup and the Recovery screen warn when it is `data/encryption.key`. File and folder names are encrypted the same way; workspace names, group names and service-token names stay plaintext (admin configuration). Backups and capsules taken before an upgrade still hold plaintext names. Outside vault workspaces it is not end-to-end: the server and its operator read plaintext. A multi-tenant drive refuses plaintext uploads, downloads and guest links (`internal/api/AGENTS.md`); KyPost save-to-drive and the personal export still take or serve plaintext. A workspace bound to a vault (`docs/superpowers/specs/2026-12-04-workspace-vaults.md`) holds only client-encrypted files and names and refuses plaintext uploads.
- Hosted storage (`KYDRIVE_S3_*`) is cell/org-scoped; `KY_CELLS` fixes the cells this deployment serves. See the owning config, objects and drive contracts. Release startup remains refused without `-tags kye2e` (suite end-to-end, `.test` issuers) or `-tags kyhosted` (private hosted build, Krotri issuers only); provider durability, scale and failover qualification remain open.
- A local pass is not production readiness or a suite-wide installer.
- Opt-in vault versions use signed ciphertext revisions and a separate catalogue.
  The web app opens My files and shared workspaces as vaults through the `cmd/vault-browser`
  WebAssembly, served from KyDrive's own origin with the persistent unverified-code notice (D13
  as amended 29 Nov); the separate-origin site in `deploy/vault-browser` stays a staging-only
  fixture. Signed native apps and the signed extension are the verified path (Q13). The
  Enterprise Key Steward is off: `KYDRIVE_KEY_STEWARD` other than `off` refuses startup.
  CryptPad staging co-editing covers DOCX, XLSX and PPTX with witnessed membership and room
  authorization. The standalone staging gateway in `deploy/vault-gateway/` exposes only
  guarded relay operations.
  `docs/VAULT-INTEGRATION.md` owns verification and rollout boundaries.
- Hosted personal export is a separate, restricted SSO path during scheduled org deletion (`internal/api/export.go`); it includes the member's My files, trash and retained versions only. It does not enable multi-tenant startup or establish hosted readiness; the remaining tenancy design phases still apply.
- Personal files belong to one active account’s private workspace; shared files use group grants. Server handover of a leaver's files is removed (whole-drive E2E 14A): under end-to-end encryption only a member re-wrapping keys, or the Key Steward, can hand files over. Any folder or file, personal ones included, can also be shared with people or groups as reader, editor or manager (shares only add; a folder share covers its subtree; a deactivated owner's personal shares stop). The sidebar lists My files, Shared with me and shared workspaces directly. New file creates a blank whiteboard only; Euro-Office and blank Office files are removed (whole-drive E2E 10), so in the web app every other file downloads.
- KyPost (`docs/KYPOST.md`, suite contract section C) saves mail attachments into a person's own My files (`Mail attachments`), through signed routes and 15-minute upload tickets, only while that person's switch is on; its peer context is defined in `internal/drive/access.go` and can do nothing else. KyPost's link and fetch routes, its guest links, KyDrive's Email a link and the picker are removed (whole-drive E2E 6, OQ4 a); their routes answer 404. KyPost viewing copies are removed (whole-drive E2E 6, 10); their routes answer 404.
- Shared files are workspace-owned and survive user/group deletion. Administration does not bypass content grants.
- Production integrations use HTTPS, stable OIDC subject/SCIM externalId mapping, durable secrets and authenticated service APIs.
- Recovery uses `ky-primitives/recoveryclient`; no copied library crypto. Sealed metadata binds the exact Restic snapshot and includes every integration secret needed for restore. `KYDRIVE_BULK_BACKUP_REPOSITORY` is a local path outside the data directory or an offsite `s3:https://` or `rest:https://` repository; credentials come only from `KYDRIVE_BULK_BACKUP_CREDENTIALS_FILE` (allowlisted S3 and rest-server keys), reach only the restic child, and are sealed in the capsule so a restore needs nothing else. A weekly `restic check --read-data-subset=5%` follows a scheduled deposit. NAS-local snapshots are not independent recovery copies; the pilot has not yet configured an offsite one.
- Versions and blobs are removed only by an explicit manager purge of trashed items or old versions, by retention, or as orphans; purges and retention are audited. Retention: a drive-wide trash age (Server settings, default 90 days, 0 = off) applies to every workspace including My files, a shared workspace's own `trash_days` overrides it, and `keep_versions` is per shared workspace, off by default. Metadata commits before blob removal, and a blob is removed only when the purging transaction found it unreferenced, or by the hourly orphan sweep once no version names it and it is over an hour old. Restic bulk snapshot pruning (admin `bulk_retention` policy, run by the scheduler at most daily, audited as `system`) is opt-in, off by default, never forgets the newest KY_BACKUP_KEEP deposit snapshots. KyRecovery-held capsules older than the policy may name forgotten snapshots: set the policy to outlive KyRecovery's retention. An append-only rest-server or Object Lock repository refuses prune by design.
- Compose and the Kubernetes drive pod drop all capabilities, forbid privilege escalation and mount the root filesystem read-only with a `/tmp` tmpfs/emptyDir; the server writes only to its data, backups and bulk volumes and `/tmp` (Restic packs, SQLite temp files). CLI subcommands run in the container need output paths on those volumes (e.g. `export-capsule -out /app/backups/...`). Subcommands that operate on a deployment refuse a missing key or database (`config.LoadExisting`) rather than creating one; only the server and `init-admin` create them.
- The runtime image is distroless static (no shell, `apk` or `wget`), running as 1000:1000. Its only external program is Restic, copied from the digest-pinned official static image; a new external program needs a static build copied in the same way. Directories are made in a builder stage and copied with `--chown`. Health checks (image, Compose) run `/app/kydrive-server healthcheck`, which asks `/readyz` on loopback `KY_PORT`. Builder stages run on `$BUILDPLATFORM` and cross-compile for `$TARGETARCH`.
- `runServer` starts its background jobs through `startJobs` (`cmd/server/worker.go`): directly in single mode, and in multi-mode PostgreSQL only on the `scheduled-worker` lock holder, all together, cancelled when it loses the lock. `StartKyPost` runs on every replica.
- `runServer` stops HTTP, cancels the scheduler, retention, storage pool and blob-sealing workers and any backup still collecting its payload, and waits for them, detached backup handlers and upload completions before closing the store. Shutdown timeout closes remaining HTTP connections. Compose's 20m grace period exceeds HTTP drain plus the library backup wait budget.
- `apply-setup --capabilities` advertises `restore-reset` without opening data, so filesystem-restore orchestrators can refuse older images before changing their target and invoke offline `restore-reset -to <root>` before startup. Capsule `restore` invalidates restored bearer grants and turns scheduled deposits off (`backup_interval_sec` 0) before returning success, and says so; an administrator turns them back on. A failed reset keeps the server offline until `restore-reset -to <opened>` succeeds; it uses only the extracted database and key and preserves content, accounts and integration config. `docs/RESTORE.md` owns reconciliation of directory and password changes after the snapshot.
- `docker-compose.strong-crypto.yml` sets only `GODEBUG=fips140=on` on `app`; `docs/STRONG-CRYPTO.md` owns the key-size table, the profile, the HTTPS edge and the out-of-scope list (Restic, proxies, clients). A change to a key KyDrive generates, accepts or verifies, or to an outbound TLS client, updates that guide.
- Keep generated credentials, database files, rendered Secrets, opened capsules and bulk repositories out of Git and Docker build contexts.
- `docker-compose.yml` and `.env.example` default `KY_IMAGE` to `ghcr.io/busnes-app/kydrive-server:stable`, which `release-image.yml` moves to each newest release, `vX.Y.Z.N` included (`TestComposeDefaultsToStable`, `internal/api`; quick start; the README tells production to pin the digest); `docker-compose.build.yml` overrides it with the local `kydrive-server:local` build.

## User Preferences
- Whole-drive end-to-end encryption (owner, 2026-11-27 and 2026-11-28; `docs/superpowers/specs/2026-11-28-whole-drive-e2e-decisions.md`): decided, not built yet. All of KyDrive becomes end-to-end encrypted and CryptPad replaces Euro-Office. Euro-Office, server-side conversion, search, thumbnails and zips, WebDAV and app passwords, MCP and agent tokens, and organisation links are retired; clients convert ODT/ODS/ODP/RTF/CSV to DOCX/XLSX/PPTX when opened for editing, warning of formatting loss, and PDF is view-only on the device. KyPost becomes an owner-only drop box without viewing copies. Decrypting code ships only in signed native apps (desktop first) and a signed browser extension, never from a server. Hosted recovery is a recovery key plus members re-adding keys; escrow exists only on Enterprise (Key Steward). This supersedes the 2026-11-23 Priority 2 hosted Office qualification and the Euro-Office editor lines below. Until the code changes, contracts in this file describe the current code. Built so far: the removals of WebDAV, app passwords, MCP, zips, search, previews, handover and Euro-Office with its viewing copies; the hosted (multi-tenant) refusal of plaintext uploads, downloads, guest links and KyPost upload tickets; web workspaces as vaults with member re-wrap (`docs/superpowers/specs/2026-12-04-workspace-vaults.md`; the CryptPad editor inside the web app is not built); end-to-end public links (guest links A: ciphertext with the key in the `/s/` fragment, owner limits, copyright strikes; `docs/PUBLIC-LINKS.md`).
- Preserve the current Android photo-backup owner; no duplicate mobile work. First-party password managers are excluded, existing-manager compatibility is sufficient, new integration is optional, and optional VPN/AI direction creates no work.
- Bootstrap and operator-reset passwords must be replaced before privileged use; resets and replacements, and directory deactivation, revoke sessions/MFA and every credential the account issued (service tokens, linked computers, guest links); reactivation revives none. Organisation links are removed (whole-drive E2E 6).
- Hosted Office qualification (owner, 2026-11-23, Priority 2): after the hosted shared-storage, tenancy, isolation, reliability, security and launch gates, qualify and package the existing Euro-Office DOCX/XLSX/PPTX integration. **Superseded by the 28 Nov decisions (D10)**: nothing is qualified.
- Euro-Office is the editor and may run in production on Docker (`docker-compose.office.yml`, `docs/EURO-DOCKER.md`) or Kubernetes behind the provenance, HTTPS and acceptance gates. **Superseded by the 28 Nov decisions (D10)**: Euro-Office, its overlay, render profile, provenance docs, editor sessions and KyPost viewing copies are removed, and their routes answer 404. No Nextcloud or ONLYOFFICE product deployment.
- People/groups live in KyIdentity. Group permission administration lives in KyDrive. The installation owner’s KyIdentity account must receive an explicit KyDrive administrator grant; do not leave owner administration dependent on an undisclosed local recovery login. Use the audited set-directory-role CLI with the exact directory subject.
- Reserve a distinct local recovery administrator username when the directory also uses `admin`; use the audited `rename-local-admin -from admin -to recovery-admin` operator command on existing installations. Directory provisioning never adopts the local account.
- General drive API covers uploads (single-request and resumable), downloads, folders, versions, trash, quotas and workspace-scoped service credentials. WebDAV, app passwords, MCP, agent tokens, the agent skill and server folder zips are removed (whole-drive E2E 3A, 5A, 14A); their routes answer 404 and their tables (`drive_app_passwords`, `shared_dav_locks`) stay unused until one later drop-tables schema version. Desktop sync (M7): client mtimes, a per-workspace change feed and snapshot, and per-device credentials linked by browser approval (`internal/api` `drive_changes.go`, `devices.go`) serve the `Busnes-app/kydrive-desktop` client, which is not yet released. SMB and HA are deferred. Server search (names and contents), thumbnails, previews and leaver handover are removed (whole-drive E2E 1A, 2A, 14A); their routes answer 404, and `drive_search_index`/`drive_search_queue` stay unused until a later drop-tables schema version.
- Preserve shared Busnes light/dark themes, named themes and saved browser choices.
- TLS pin rollover (owner, 2026-11-16): KyDrive must also work through Cloudflare. Sign the certificate in `KYDRIVE_TLS_CERT_FILE`; without it, sign the leaf a probe of `KY_APP_URL` reaches only when the operator opts in with `KYDRIVE_TLS_PIN_PROBE=true` (a front with no certificate to mount, such as Cloudflare Tunnel; warned at startup, residual risk in `docs/ASSURANCE-CASE.md`). Neither: 503. KyPost follows the same rule.
- OneDrive/SharePoint parity decisions (2026-10-07), planned in `docs/superpowers/plans/2026-10-07-onedrive-parity-roadmap.md`: per-workspace opt-in retention (admin-set, off by default) plus manager purge; an admin hands a leaver's My files to a shared workspace or named colleague (shipped, removed by whole-drive E2E 14A); sharing covers people, per-folder grants, organisation links (removed by whole-drive E2E 6) and external guest links; independent bulk backup goes offsite (S3-compatible or rest-server over HTTPS, shipped). Current contracts above stay binding until each milestone ships and rewrites them.

## Verification
- CI’s `checks` job fuzzes the configuration cell and trusted-proxy parsers with bounded Go fuzz runs; `internal/config/AGENTS.md` owns their checks and limits.
- `scripts/measure-cryptpad.sh` runs the CryptPad cost matrix (`TestVaultCryptPadMeasure` plus `scripts/measure-cryptpad.mjs`) on the staging stack; `--dry-run` checks it without Docker or Chrome. Method and results: `docs/superpowers/specs/2026-11-29-cryptpad-cost-measurements.md`.
- `PATH=/path/to/restic:$PATH go test -race -count=1 -timeout=20m ./...`, `go vet ./...`, `go mod verify`; Restic-backed tests require the executable. CI repeats the Go test suite (without `-race`) with `GODEBUG=fips140=on` (the supported strong-key profile), runs the PostgreSQL/S3 race leg dynamically over packages referencing `internal/testdb` or `KY_TEST_POSTGRES_DSN`/`KY_TEST_S3_*`, runs `python3 docs/check-strong-crypto-compose.py`, and runs `scripts/check-pqc-tls.sh` (refuses `CurvePreferences` in non-test Go code and `tlsmlkem` overrides outside tests/docs, and asserts `X25519MLKEM768` via `pqtls.RequireHybrid` in default and FIPS modes).
- Full Go suites use a fresh run (`-count=1`) and a 20-minute per-package timeout in CI and Makefile targets. The real-password API suite can exceed Go's ten-minute default; preserve its assertions and password parameters.
- `go test -race ./cmd/server -run '^TestInstallerPreparation$' -count=1` checks native
  metadata staging/check/resume and input refusal without UI rendering or a running server.
- `cd web && npm ci && npm test && npm run build:vault && npm run build` (`build:vault` needs Go: it compiles `cmd/vault-browser` to `web/vault.wasm`) before Go builds/tests that need the UI. `web/dist` is build output embedded by `go:embed`, not committed (only `.gitkeep`); CI and the Docker image build it from source. Then `go build -o .browser/server ./cmd/server && go build -o .browser/vault-witness ./cmd/vault-witness && cd web && npm run test:browser`.
- `scripts/smoke-test.sh .browser/server` (binary path argument; defaults to `./kydrive-server`) against the built binary; `python -m unittest discover -s deploy -p '*_test.py'`.
- `scripts/check-test-build-tag.sh` (CI `checks`) keeps the `kye2e` end-to-end and `kyhosted` hosted build tags confined to `internal/config/gate_*.go`, forbids `-tags`/`GOFLAGS` in release build paths, and runs `internal/config` under `-tags kye2e` and the whole module under `-tags kyhosted` (single-tenant tests skip there through `config.HostedBuild`); `scripts/check-release-image.sh <image>` (CI `checks` and `release-image.yml`, before push and on the pushed digest) confirms no `kye2e` or `kyhosted` tag in `go version -m`, that a complete multi-tenant configuration still ends in the release refusal, and that `KYDRIVE_VAULT_BROWSER_ORIGIN` is refused.
- `scripts/check-image-layers.py` (CI `checks`, fed by `docker save`) fails if any file under `/app` is stored in two image layers or is not owned by 1000:1000. Set ownership with `COPY --chown`, never a later `chown -R`.
- The `checks` job's `release binary is repeatable` step rebuilds `web/dist` and `./cmd/server` the way the Dockerfile does (`-trimpath`, from `git archive` copies) in two directories and requires identical bytes. Keep the Dockerfile's `go build` and that step in step; `docs/VERIFYING-RELEASES.md` gives users the same commands.
- `kyverify-manifest.yml` builds the unsigned KyVerify manifest on separate runners and compares the bytes in the required `test` gate. For tag inputs and offline signing boundaries, see `docs/VERIFYING-RELEASES.md`.
- `docker build --platform linux/amd64 -t kydrive-server:local .`; run health/restart/recovery checks locally. Master CI publishes only the image built after passing checks, under its commit tag, and verifies GitHub build provenance; no mutable latest promotion.
- The version has one source: `internal/appversion/VERSION` (`X.Y.Z`, the release line; `web/package.json` has no version). Go code calls `appversion.String()`; a release image build sets the tag's full version through `-ldflags -X …/internal/appversion.release` (Dockerfile `ARG VERSION`), so images report `X.Y.Z` or `X.Y.Z.N` and source builds report the line.
- Publishing a GitHub release `vX.Y.Z` or `vX.Y.Z.N` runs `release-image.yml` (a dispatch on a published release's tag runs it too). It refuses a malformed tag, a tag whose `X.Y.Z` disagrees with `internal/appversion/VERSION`, and any commit on which a ci.yml job in its `REQUIRED` list (`test`) did not pass. It then builds `:X.Y.Z[.N]` with provenance and SBOM, then attests and verifies it (identity `release-image.yml@refs/tags/<tag>`). Before pushing it refuses a version tag that already exists in GHCR, and fails on any lookup error other than not found; GHCR itself does not lock tags. It then moves `:stable` to that digest only for the highest non-prerelease, and asserts and verifies `:stable`. `:stable` is the only mutable tag; master CI publishes commit tags only. A job added to ci.yml must be added to `REQUIRED` too.
- `dependency-release.yml` runs daily at 22:47 UTC: if Dependabot commits landed on `master` since the newest release on the current line and the push CI run on `master`'s tip succeeded, it publishes the next `vX.Y.Z.N` (one per day however many PRs merged) and dispatches `release-image.yml` on it, since a `GITHUB_TOKEN` release raises no release event. Run by hand, it releases `master` without the Dependabot condition. It waits while the line in `VERSION` has no `vX.Y.Z` release: bump `VERSION` and publish `vX.Y.Z` by hand for a new line.
## Child DOX Index
- `docs/` — operator restore runbook, deployment/client/recovery guides, mdBook manual, release verification and the assurance case.
- `CONTRIBUTING.md` (root-owned) — contribution process, test policy and the coding standard with the CI step enforcing each.
- `internal/config/` — environment parsing, durable secrets and configuration validation.
- `internal/store/` — base identity repositories, atomic group replacement, PostgreSQL replica coordination and SQLite initialization.
- `internal/drive/` — workspace/file domain, immutable blob publication, grants and service sessions.
- `internal/vault/` and `cmd/vault-witness/` — signed vault membership, opaque receipts and the independently operated checkpoint service.
- `pkg/vaultclient/` — shared client vault verification, ciphertext revisions and editor binding.
- `cmd/vault-browser/` — staging-only WebAssembly adapter for the vault acceptance fixture.
- `internal/crypto/` — inherited application encryption helpers over shared primitives.
- `internal/auth/` — local/bootstrap password authentication, sessions, CAPTCHA and CSRF. Two-factor sign-in is KyIdentity's; KyDrive has no local MFA.
- `internal/sso/` — KySignOn OIDC verification and signed directory webhook.
- `internal/scim/` — KyIdentity-compatible Users/Groups provisioning.
- `internal/backup/` — recoveryclient adapter, consistent metadata, Restic bulk binding and restore drill.
- `internal/testdb/` — disposable test databases.
- `internal/qmark/` — PostgreSQL through pgx with SQLite's `?` placeholders.
- `internal/objects/` — the store of blobs, blob caches and upload staging: files, or an S3-compatible bucket for the hosted install (tenancy R2).
- `internal/api/` — HTTP transport and authorization middleware.
- `web/` — shared-drive UI, recovery administration, theme behavior and browser checks.
- `deploy/` — reviewable NAS/Kubernetes rendering contracts and tests.

## Operator documentation

`INSTALL.md` is the root-owned standalone entry point. When installation prerequisites, bootstrap, persistence or verification change, update it together with `README.md` and the linked operator guides.


## README and topic guides

Keep `README.md` as the concise product overview and navigation. Detailed procedures live in `docs/DEVELOPMENT.md`, `docs/DEPLOYMENT.md`, `docs/PERMISSIONS.md`, `docs/CLIENTS-AND-EDITOR.md`, `docs/RECOVERY-AND-ENCRYPTION.md`, `docs/VERIFYING-RELEASES.md`, `docs/ASSURANCE-CASE.md`, `docs/STRONG-CRYPTO.md`. Update the owning topic guide and preserve README links when a procedure changes. Commands in these guides run from the repository root.
