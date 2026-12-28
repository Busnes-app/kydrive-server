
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

- Keep this root file under 16 KB; put new detail in the child doc that owns it.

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
Root owns product identity, CLI lifecycle, Compose/Docker packaging, shared verification, operator documentation and `CHANGELOG.md` (interface and behaviour changes). A pull request never edits `CHANGELOG.md`: it adds its entry as `changelog.d/<name>.md` (`changelog.d/README.md`). Domain packages own contracts in the Child DOX Index.

## Child DOX Index
- `docs/` — operator restore runbook, deployment/client/recovery guides, mdBook manual, release verification and the assurance case.
- `CONTRIBUTING.md` (root-owned) — contribution process, test policy and the coding standard with the CI step enforcing each.
- `internal/config/` — environment parsing, durable secrets and configuration validation.
- `internal/store/` — base identity repositories, atomic group replacement, PostgreSQL replica coordination and SQLite initialization.
- `internal/drive/` — workspace/file domain, immutable blob publication, grants and service sessions.
- `internal/vault/` and `cmd/vault-witness/` — signed vault membership, opaque receipts and the independently operated checkpoint service.
- `pkg/vaultclient/` — shared client vault verification, ciphertext revisions and editor binding; `vaulttest` conformance suite and its `cmd/vault-conformance` exporter.
- `pkg/vaultmobile/` — the vault client phone apps embed through gomobile: sign-in, checks and opened files.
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
- `docs/agents/local-contracts.md` — drive domain, security and runtime contracts; read before editing service behavior.
- `docs/agents/user-preferences.md` — product and suite preferences; read before changing user-facing behavior.
- `docs/agents/verification.md` — verification contracts; read before changing or verifying affected code.
