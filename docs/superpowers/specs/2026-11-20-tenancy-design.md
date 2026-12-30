# KyDrive tenancy: single-tenant and multi-tenant (SaaS), design

Date: 2026-11-20. Status: design approved, with the owner's answers to its questions (2026-11-20). Amended 2026-11-22 by owner decision: multi-tenant requires PostgreSQL and runs as several replicas across hosts (D2, D13, build steps R1 to R4). The owner approved that amendment (#162), and R1 is built (#168, #169). Amended again 2026-11-22 by owner decision: per-org data keys in multi-tenant mode (D14, step K), and an end-to-end vault in its own spec (D15). This second amendment awaits the owner's approval. Amended 2026-11-23 by owner decision: every paid plan, Business included, is an org on the shared install, and only Enterprise gets a dedicated install (owner decision 5, D16). Amended again 2026-11-23 (ky-launch#4): object storage is mandatory in multi mode, shared data passes to a successor on Delete everything, no automatic version pruning at launch, and a Business pool counts paid seats; the Quotas section follows KyIdentity's storage contract (T #290).

KyDrive today serves one organisation per install. This note adds a second mode to the same
binary: **multi-tenant**, one shared install for every paid plan on the hosted service
(Personal, Couple, Family and Business), with data separated by organisation (org). **Single-tenant** is today's behaviour,
and it does not change for existing installs.

Owner decisions (fixed, not reopened here):

1. One binary, both modes. Single-tenant stays unchanged on upgrade. Multi-tenant is a mode.
2. Organisations under one sign-in: one KyIdentity issuer for every customer. Each customer
   account is an org (decision 5), and tokens carry an opaque `org_id`. KyDrive runs as
   one shared multi-tenant install. Per-customer realms were rejected.
3. One org per account. There is no org switcher.
4. No administrators inside customer orgs. Only our staff are administrators, and customers
   are members. Single-tenant installs keep their own administrators.
5. **Every paid account is an org** (2026-11-23, replacing "businesses get their own
   install"). Personal is an org of 1 member, Couple 2, Family up to 6, and Business N seats
   for small teams. All four run on the shared multi-tenant, multi-server install. Only
   Enterprise gets a dedicated install, which is single-tenant (SQLite is fine there).
6. Stripe lives only in a separate billing service, built later. KyDrive has no billing code.

Line references are to KyDrive `origin/master` at `cb492e0`. **T** is KyIdentity's tenancy
spec, `docs/superpowers/specs/2026-11-19-tenancy-design.md` at `origin/master` `2e304a4`.
"Unverified" marks a claim this note did not check in code or by running it. A bare file
name is the only file of that name in the repository, except `store.go`, `devices.go`,
`guest.go` and `handover.go`, which mean the `internal/drive` file unless a path is given.
`AGENTS.md` alone is the root one. The 2026-11-22 amendment's references are to `origin/master`
at `949537b`, and "the replica pattern" is ky-server-base `docs/REPLICAS.md`.

KyIdentity's step 3 (`org_id` in tokens, userinfo and logout tokens, signed webhooks and
`/api/suite/orgs`, T "Phased build plan") has not landed. Nothing below can be built past
PR 3 until it does.

## Summary

| | Single-tenant (self-hosted, Enterprise) | Multi-tenant (hosted: Personal, Couple, Family, Business) |
|---|---|---|
| Mode | `KYDRIVE_TENANCY=single` (default) | `KYDRIVE_TENANCY=multi`, fresh database only |
| Database | SQLite (default), one writer (root `AGENTS.md`, "One SQLite writer"), unchanged; or PostgreSQL, moved to with `migrate-postgres` (R1) | PostgreSQL only (D2) |
| Deployment | one instance | several replicas across hosts: one database, shared file storage, one elected worker (D2, D13) |
| Orgs | one default org, never named in tokens (T D4) | one per customer, mirrored from `GET /api/suite/orgs` (D3) |
| Accounts | SCIM from KyIdentity, sign-in links by `sub` (`docs/PERMISSIONS.md:9,13`) | created at first sign-in from the verified token, kept current by the signed webhook (D5) |
| Administrators | local recovery admin and directory accounts given the role (`docs/PERMISSIONS.md:32`) | staff accounts only (D9) |
| Shared workspaces | created by administrators or from suite groups | from suite groups only (D10) |
| Organisation links | anyone signed in to the install | anyone signed in to **the link's org** (D6) |
| Guest links | unchanged | unchanged: the only deliberate cross-org path (D6) |
| Quota | per workspace (`drive_workspaces.quota`, `store.go:98`) | one pool per org across every suite app, held by KyIdentity (D7) |
| Blob layout | `<data>/blobs/<uuid>` (`drive_handlers.go:371`) | the same flat names, as objects in S3-compatible storage, or on a shared volume until it is ready (D8, D13, R2) |

## Decisions

| # | Decision | Why |
|---|---|---|
| D1 | `KYDRIVE_TENANCY=single` (default) or `multi`, recorded in `server_settings` at first start. A later start with the other value refuses to start. `multi` is accepted only on an empty database. Converting a single-tenant install is out of scope. | Install-time, as for KyIdentity (T D1). An empty database avoids rewriting existing rows, and lets the multi-only DDL (see Triggers, "Mode-only DDL") be created on empty tables. |
| D2 | **Multi-tenant requires PostgreSQL and runs as several replicas across hosts** (amended 2026-11-22). SQLite stays single-tenant only, unchanged byte for byte. Startup refuses `KYDRIVE_TENANCY=multi` unless the install is replica-capable (D13). PostgreSQL also serves single-tenant installs, which can move to it with `migrate-postgres` (R1). Multi-tenant still starts only on an empty database (D1). | Owner decisions of 2026-11-22: KyDrive is in scope for distributed hosting, and multi-tenant on one SQLite writer and one instance contradicts that. KyIdentity (T D2), KyCalendar (its D2) and KyPost (K2) already require PostgreSQL for multi-tenant. Today the drive store opens only on SQLite (`internal/store/sqlstore.go:54-60`; root `AGENTS.md:90`), so R1 to R4 are new work. The original D2 (SQLite, one writer, one instance) is withdrawn. |
| D3 | KyDrive keeps a local org registry, `drive_orgs(id, status, revision, enabled, storage_bytes, purged, seeded, retention_after)`, filled from `GET /api/suite/orgs` (T "Suite directory"). Since 2026-11-23, `storage_bytes` holds the org's suite-wide pool (`storage.pool_bytes` in the poll), and new columns hold KyDrive's grant from KyIdentity: `grant_ceiling`, `grant_expires` and `report_seq` (D7, Quotas). The registry is filled with one exception: the staff org's row, seeded from `KYDRIVE_STAFF_ORG` and never overwritten by the poll (Local accounts). Polled about every 60 s with `since=<revision>`. Single-tenant has one row, the default org, with the fixed ID T uses (`00000000-0000-0000-0000-000000000001`), `active`, unlimited. A multi-tenant database has no default org row (see Triggers). | The org's status and quota must be readable inside the same SQL statement that authorizes a request. The default org gives single-tenant one code path. |
| D4 | Every org-owned table gets `org_id TEXT NOT NULL`. Triggers with the same names on both backends make it immutable, require it to exist in `drive_orgs`, and refuse a row that links two orgs (shares, grants, group members, link openers, personal-workspace owners). Isolation is enforced in the application, and the triggers are a second layer. | T D3 makes the same choice. On PostgreSQL `org_id` is also a real foreign key to `drive_orgs(id)` (R1). Both backends run the same statements, and every access decision already goes through `rankSQL` and `itemRankSQL` (`access.go:17,33`), so adding one org predicate there covers most paths. The triggers catch a path that forgets it. |
| D5 | In multi-tenant mode, inbound SCIM is off (`/scim/v2` answers 404). A local account is created at first sign-in from the verified ID token's `sub` and `org_id`, so auto-provisioning is forced on. The signed webhook keeps accounts current. Groups come only from suite groups. | KyIdentity turns generic outbound SCIM targets off in multi-tenant v1 (T "Per-org features"), and SCIM bodies carry no org. Members of every plan, Business included, are added through KyIdentity (the billing portal or staff, within the org's seats), so first sign-in creates every account KyDrive needs. A business that syncs its own directory is Enterprise. If T's business-org amendment turns per-org SCIM on for Business, this decision is revisited (unverified: that amendment has not landed). |
| D6 | Organisation links (`scope='org'`) become org-scoped: only an active member of the link's org can open one. Guest links (`scope='guest'`) stay as they are: they are the only deliberate way for content to leave an org. | Today an organisation link gives "any active signed-in user" its role (`links.go:14-16`). On a shared install that means every customer. |
| D7 | **One storage pool per org, shared across every suite app** (owner decision, 2026-11-23, replacing KyDrive's own pool). KyIdentity holds each org's pool. Launch sizes: Personal 20 GB, Couple 40 GB, Family 100 GB, and Business 30 GB per paid seat (`max_seats`), seats capped at 1000 per org; KyIdentity holds both. KyDrive reports what it stores for the org and receives a headroom grant (`POST /api/suite/storage`, T #290); before a write that adds bytes it checks the grant. The check is in `fits` (`store.go:682`), the one function every byte-adding path already calls. Per-workspace `quota` is not enforced in multi-tenant mode. An org with no pool figure refuses writes. Enterprise runs single-tenant, with per-workspace quotas as today. | One number per account, shared by its members and its apps, is the plan the customer buys. Every path that adds bytes already ends in `fits` (see Quotas). Failing closed means a missing figure cannot hand out unlimited storage. The contract with KyIdentity is in Quotas. |
| D8 | Single-tenant blobs remain flat under `<data>/blobs/<uuid>`. Hosted blobs use `<app>/cells/<home_region>/orgs/<org_id>/blobs/<uuid>` (`<app>` is `KYDRIVE_S3_PREFIX`, default `kydrive`; owner, 2026-11-28); caches, views, segments and indexes use the same org prefix. A trigger on `drive_versions` refuses cross-org blob reuse. | UUIDs remain random and immutable; Contract T cell routing and per-org erasure own the hosted namespace. |
| D9 | In multi-tenant mode, the store refuses `role='admin'` for any account outside the staff org, which is `KYDRIVE_STAFF_ORG` recorded at first start (question 2). Admin routes are classed as `platform`, `org` or `refused` (see Admin surface). | Owner decision 4, and T D8. |
| D10 | In multi-tenant mode, shared workspaces exist only as suite group workspaces (`suitegroups.go:57`). Creating, renaming, deleting and re-quotaing a shared workspace through the admin API answers 404. | Customers have no administrator to create workspaces (owner decision 4). Suite groups give every plan shared folders, a Business team's included, and staff should not curate customer folders. Whether a member may create a shared workspace is question 15. End-to-end vaults (D15) are the one exception: a member creates a vault in their own org, since a suite group cannot receive a vault key. |
| D11 | An org whose `drive_orgs.status` is not `active`, or whose `enabled` is false, is served nothing, by any credential. Its data is kept, and retention, version pruning and workspace purge pause for it. Only `deleted` triggers an org-wide purge. The one other purge, an erased member's unshared files after a verified `user.erased` (A member erases their account, or leaves), goes on while the org is suspended or KyDrive is off for it, since nobody asks for it again, and waits while the org is due for deletion (amended 2026-12-24). | T downstream contract point 5. A trash age must not delete a suspended customer's files while they settle a bill. |
| D12 | The org comes from exactly three places: the verified ID token (`org_id`), a `syncauth`-verified webhook body (`org_id`), and a suite directory answer. One named exception: the local bootstrap and recovery administrators take the staff org from operator configuration (`KYDRIVE_STAFF_ORG`), since no token exists when they are created. Every KyDrive-issued credential (session, app password, agent token, device token, service token, guest link, upload ticket, editor token) takes its org from its user or workspace row, never from the request. | T downstream contract point 4. |
| D13 | A multi-tenant install is replica-capable or it does not start (2026-11-22). Startup in multi mode requires PostgreSQL; S3-compatible object storage for blobs, every derived file and upload staging (R2; owner decision 2026-11-23: there is no disk-volume fallback); the deployment key from `KY_ENCRYPTION_KEY` and the device identity key from `KYDRIVE_IDENTITY_KEY_FILE`, both outside the data directory and never minted there; and the replica plumbing of R3 and R4. The refusal names each missing piece. Each replica keeps its own data directory, never shared. | The replica pattern, "Product rollout contract" (f): state outside the database makes a product not replica-ready until it has a shared-storage contract. Today, without `KY_ENCRYPTION_KEY`, a fresh data directory mints its own key (`config.go:258-271`, `keyfile.LoadOrCreate`), so two replicas would hold two keys and could not read each other's sealed blobs. The identity key is read from the data directory unless `KYDRIVE_IDENTITY_KEY_FILE` names another file (`config.go:182-194`). |
| D14 | **Per-org data keys, multi-tenant only** (2026-11-22). Each org has one random 32-byte data key, stored only wrapped under a key-encryption key (KEK) derived from the deployment key. The server unwraps it at runtime. Everything KyDrive seals for the org is sealed under keys derived from it: blob and cache file keys, file and folder names, and search keys. Deleting the org destroys its wrapped key (crypto-shredding). Orgs cannot bring their own key. Single-tenant installs keep today's deployment-key sealing, unchanged byte for byte. | Owner decisions of 2026-11-22: the KEK is the deployment key, not a KyIdentity-held key, and there is no bring-your-own-key. Today every key is derived from the one deployment key (`sealed.go:75`, `names.go:26,30`, `search/index.go:61-73`). A multi-tenant database always starts empty (D1), so nothing is re-sealed. See "Per-org data keys". |
| D15 | **End-to-end vaults** are specified separately, in `2026-11-22-e2e-vault-design.md`: client-side encryption the server cannot read, in both modes. On a single-tenant install the org admin may hold an escrow key. The multi-tenant service has no escrow, because only staff are administrators there (owner decision 4). | Owner decisions of 2026-11-22. A vault trades search, previews, editing and admin recovery for content the platform cannot read. Per-org keys (D14) protect against storage loss and bugs, not against the operator. |
| D16 | **Plans are orgs** (2026-11-23). Personal, Couple, Family and Business are all orgs on the shared install. KyDrive treats every org the same: the org's size limit is KyIdentity's (`max_seats`, at most 1000 per org, T), and KyDrive enforces no seat count of its own. A Business pool counts paid seats (`max_seats`), not seats in use. The storage limit is the org's suite-wide pool, which KyIdentity holds and sets per org from the plan (D7), so each plan's allowance is a per-org value, not a KyDrive constant. A dedicated Enterprise install runs single-tenant. | Owner decision 5. KyIdentity is adding a `business` org kind and seat caps in parallel (folder `kyidentity-business-orgs`; unverified until it lands). KyDrive needs the kind only for UI copy (question 16), which would add it to `drive_orgs` from the poll. The pool is now decided (D7, 2026-11-23): one figure per org across apps, shared by its members. |

## KyDrive's half of the downstream contract

T "Tokens and suite contracts (multi-tenant)", **Downstream contract**, point by point:

| # | T requires | KyDrive does | Where today | Proven by |
|---|---|---|---|---|
| 1 | Refuse a token without `org_id` | The sign-on callback refuses an ID token with no `org_id` (403 "User account not provisioned", like a refused provision today), before any account lookup. So do the back-channel logout receiver (400 `invalid_request`) and the webhook (400). Single-tenant ignores the claim. | `claimsFromIDToken` reads no org (`oauth.go:145-169`); the callback looks up `sub` only (`sso_handlers.go:119`) | Callback, logout and webhook tests with the claim absent, in both modes |
| 2 | Key every row by `org_id` | Every table in the inventory marked **O** gets `org_id` (D4). Derived tables (**D**) reach it through a foreign key. Platform tables (**P**) hold no customer data. | No `org_id` anywhere (`grep -rn org_id internal` finds none) | `TestEveryTableIsClassified`, `TestOrgOwnedTablesHaveOrgID` (see Isolation) |
| 3 | Bind a local account to `(sub, org_id)`; refuse a known `sub` with a different `org_id` | `users.org_id` is set once, at account creation, from the token or webhook, and is immutable (trigger). A partial unique index on `(sso_provider, sso_subject)` for `kysignon` accounts, multi-tenant only and created by the mode-only DDL (see Triggers), makes `sub` resolve to one account. Callback, webhook, logout, suite group members and KyPost all compare the incoming `org_id` with the account's, and refuse a mismatch with the same answer as an unknown subject, plus an audit row `tenancy.org_mismatch`. | `DirectorySubject` resolves by subject alone (`sso_handlers.go:119`, `kysignon.go:92`, `kypost.go:334`, `suitegroups.go:215`); `idx_users_sso` is not unique (`migrations.go:50`) | A test per entry point: a known `sub` arrives with org B's ID |
| 4 | Take the org only from a verified token, a signed webhook or a suite answer | D12, including its one exception (local staff administrators, from operator configuration). No route reads an org from a URL, form, cookie or header, except staff's org selection on `org` admin routes (see Admin surface), which applies only after the caller is proven staff. | n/a | `TestOrgSQLNamesOrgID`'s allowlist, plus review: the only `X-Ky-Org` reader is the admin middleware |
| 5 | Stop serving an org whose status is not `active`; keep its data unless `deleted` | D11 and Lifecycle. Ordinary principal resolution checks org status and freshness. The verified `export_only` amendment grants only the separate personal export during `deletion_scheduled` (Export). | Principals check `users.status='active'` only (`access.go:20,22,43`, `apppasswords.go:223,248`, `devices.go:217,249`, `session.go:108`) | `TestSuspendedOrgServesNothing`: every credential type, before and after a status change; `TestExportOnlyAdmissionAndLifecycle` for the separate exception |
| 6 | Enforce its own quotas from `/api/suite/orgs` | D7, amended 2026-11-23: the suite-wide pool through KyIdentity's grants (`POST /api/suite/storage`) in `fits`, plus usage reports (Quotas). | `fits` checks one workspace (`store.go:682-692`) | Quota tests on every byte-adding path (see Quotas) |

## Inventory

Classes:

- **O** (org-owned): gets `org_id`.
- **D** (derived): scoped through the parent foreign key named, with no column of its own.
- **P** (platform): global, holds no customer content.
- **X**: outside the main database, scoped as described.

The rule for **D** is a real foreign key to an **O** or **D** row. A table whose parent column
has no foreign key gets its own `org_id`, even when every reader joins the parent today: that
is cheaper to prove than every join (T makes the same call for `sync_delivery_attempts`).

### Main database (`<data>/ky_server.db`), base tables

| Table | Defined | Class | Reasoning |
|---|---|---|---|
| `schema_migrations` | `migrations.go:373` | P | Schema version |
| `users` | `migrations.go:28` | O | Root of each org's accounts. `username` stays globally unique (`:30`, and `idx_users_username_lower` at `:251`): KyIdentity makes username equal the email, which is globally unique (T D5). |
| `sessions` | `migrations.go:52` | D | `user_id` FK |
| `groups` | `migrations.go:77` | O | Suite groups and, in single-tenant, SCIM groups. `display_name` is globally `UNIQUE` (`:79`). Multi-tenant creates only suite groups, named `suite-group:<kyid>` (`suitegroups.go:76`), and KyIdentity group IDs are unique, so the global unique stays and no table rebuild is needed. |
| `group_members` | `migrations.go:85` | D | `group_id` and `user_id` FKs. A trigger refuses a row whose user and group are in different orgs. |
| `audit_records` | `migrations.go:91` | O | `org_id` nullable: NULL is a platform event (as T's `audit_events`). |
| `server_settings` | `migrations.go:102` | P | Platform settings, `tenancy_mode` and `staff_org` included |
| `mfa_challenges` | `migrations.go:194` | D | `user_id` FK. Unused since local MFA was removed (`internal/store/AGENTS.md`). |
| `sso_logouts` | `migrations.go:263` | P | Fence by `sid`. One issuer, so `sid` is global. |
| `sso_subject_logouts` | `migrations.go:267` | P | Fence by provider and subject. Subjects are global at one issuer. |
| `device_pairings` | `migrations.go:63` | n/a | Dropped by migration 6 (`migrations.go:231-240`) |

### Main database, drive tables

| Table | Defined | Class | Reasoning |
|---|---|---|---|
| `drive_schema` | `schema.go:243` | P | Drive schema version |
| `drive_key` | `names.go:44` | P | Deployment key fingerprint |
| `drive_name_scrub` | `names.go:115` | P | Migration marker |
| `drive_workspaces` | `store.go:98` | O | Root of every org's content |
| `drive_personal_workspaces` | `store.go:99` | D | `workspace` FK. `owner` has no FK, so a trigger requires the owner's org to equal the workspace's. |
| `drive_grants` | `store.go:100` | D | `workspace` and `group_id` FKs. A trigger requires one org. |
| `drive_folders` | `store.go:101`, rebuilt `schema.go:19` | D | `workspace` FK |
| `drive_files` | `store.go:102` | D | `workspace` FK |
| `drive_versions` | `store.go:104` | D | `file_id` FK. D8's blob trigger lives here. |
| `drive_events` | `store.go:105` | O | No FK, and events outlive their user. `org_id` nullable: NULL for `system` events that touch no org. |
| `drive_service_tokens` | `store.go:97` | O | `user_id` and `workspace` have no FK |
| `drive_editor_sessions` | `store.go:106` | D | `file_id` FK |
| `drive_editor_documents` | `store.go:107` | O | `file_id` has no FK. Euro-Office finds it by document key. |
| `drive_editor_saves` | `store.go:108` | O | `key` has no FK |
| `drive_blob_retire` | `schema.go:30` | P | Maintenance queue of blob IDs: no names, no content |
| `drive_upload_sessions` | `schema.go:43` | D | `workspace` FK |
| `drive_upload_segments` | `schema.go:45` | D | `session` FK |
| `drive_app_passwords` | `schema.go:47`, scopes `:71-73` | O | `user_id` has no FK. Holds WebDAV passwords and agent tokens. |
| `drive_shares` | `schema.go:51` | D | `workspace` FK. A trigger requires a `user` or `group` principal in the workspace's org. |
| `drive_links` | `schema.go:56` | D | `workspace` FK |
| `drive_link_users` | `schema.go:58` | D | `link` FK. A trigger requires the opener's org to equal the link's (D6, at the database level). |
| `drive_changes` | `schema.go:63` | O | `workspace` has no FK |
| `drive_change_floor` | `schema.go:65` | O | `workspace` has no FK |
| `drive_devices` | `schema.go:66`, key `:130` | O | `user_id` has no FK |
| `drive_device_codes` | `schema.go:68` | O | `user_id` has no FK |
| `drive_blob_kyb1` | `schema.go:75` | P | Maintenance queue of blob IDs |
| `drive_peer_settings` | `schema.go:110` | O | `user_id` has no FK |
| `drive_peer_folders` | `schema.go:111` | O | `owner` has no FK |
| `drive_peer_tickets` | `schema.go:112` | O | `owner` has no FK |
| `drive_peer_picks` | `schema.go:116` | O | `owner` has no FK |
| `drive_peer_guest` | `schema.go:118` | O | `user_id` has no FK |
| `drive_view_copies` | `schema.go:122` | O | `user_id` and `workspace` have no FK |
| `drive_suite_groups` | `schema.go:127` | D | `workspace` and `grp` FKs. A trigger requires one org. |

Tables this note adds:

| Table | Class | Reasoning |
|---|---|---|
| `drive_orgs` | P | The tenant registry (D3), target of every `org_id`. A deleted org's row stays as a tombstone with `status='deleted'` and `purged` set, so its ID is never reused (T "Data model"). |

### Search index (`<data>/search/index.db`, `search_index.go:61`)

Its own SQLite file (`search/index.go:37-40`), never backed up and always rebuildable (search
`AGENTS.md`). Class **X**: derived and mixed across orgs.

- `docs` rows carry only `Ref`, a keyed HMAC of blob and kind. `postings` hold term hashes.
  `queue` holds file IDs. `meta` is platform.
- Isolation comes from the caller. `Match` scores only the refs the caller passes, which are
  the caller's readable files (search `AGENTS.md`, `Match`), so another org's documents
  neither match nor shape the ranking. Org scoping of readable files (Isolation) is enough.
- The prefix vocabulary (`<data>/search/vocab`) is drive-wide, and nothing but a full
  rebuild removes a word from it (search `AGENTS.md`, "Vocabulary"). Expansion keeps only
  words present in the caller's refs, so the answer is scoped. But a deleted org's words stay
  in the sealed vocabulary until a rebuild, so an org purge requests one (see Lifecycle).
- **Multi-tenant (D2, R2).** The index cannot stay a file: SQLite on a network filesystem is
  not a replication mode (the replica pattern, first section), and each replica's data
  directory is its own. Since the owner's decision of 2026-11-23 (question 14), each org's
  `docs`, `postings`, `meta` and sealed vocabulary are one sealed index object in object
  storage, and `queue` moves to PostgreSQL, with aggregate rows linked to `drive_orgs` by foreign keys. Only the
  elected worker's indexer writes them (R2, R3). `Match` and its caller-scoped refs are unchanged, so the
  isolation argument above still holds.

### Filesystem under `<KY_DATA_DIR>`

| Path | Defined | Class | Reasoning |
|---|---|---|---|
| `blobs/<uuid>` | `drive_handlers.go:362`, `blobs.go:20-36` | O, through `drive_versions.blob` | Sealed under the deployment key, bound to the blob ID (`blobs.go:22`). Named by a random UUID, never by digest. |
| `blobs/.upload-*` | `blobs.go:48` | transient | Staging before rename. The orphan sweep removes them after an hour (`blobs.go:113-148`). |
| `staging/<session>/…` | `drive_uploads.go:17`, `uploads.go:159-206` | D, through `drive_upload_sessions` | Resumable upload chunks |
| `view/<blob>` | `kypost_view.go:27`, `viewcopies.go:158-169` | O, through `drive_view_copies` | KyPost viewing copies |
| `thumbs/<blob>` | `drive_preview.go:32`, `thumbs.go:294-306` | derived | Named by blob, never digest. Swept once no version names the blob (`drive_retention.go:91`). |
| `text/<blob>` | `document_text.go:35` | derived | Sealed extracted text. Swept like thumbnails (`drive_retention.go:94`). |
| `search/index.db`, `search/vocab` | `search_index.go:61` | X | Above |
| `encryption.key`, `identity.key` | `restorereset.go:67`, `config.go:89` | P | Deployment and device-signing keys |
| `installer/<setup UUID>/` | root `AGENTS.md` | P | Installer channel, single-tenant only (as in T) |
| `drill/` | `drill.go:216` | P | Restore-drill residue |
| `initial-admin-password` | `main.go:351` | P | Bootstrap |
| Backups: capsules and the Restic bulk repository | `payload.go:251`, `bulk.go:273-294` | P (whole install) | Every org in one capsule and one snapshot, as in T "Replicas, Postgres and backups" |

**Multi-tenant (D13).**
- `blobs/`, `staging/`, `view/`, `thumbs/` and `text/` move to the shared storage of R2. All
  five are rooted at the data directory today (`drive_handlers.go:371`, `drive_uploads.go:17`,
  `kypost_view.go:27`, `drive_preview.go:32`, `document_text.go:35`). Every one of them is
  sealed under the deployment key, staging segments included (`uploads.go:18-20,193`).
- `search/` moves into PostgreSQL (Search index, above).
- `encryption.key` and `identity.key` must not exist in the data directory.
- `installer/` is refused (4a).
- `drill/` stays per replica. `initial-admin-password` is written once, by the replica that
  creates the bootstrap administrator (step 6), to its own data directory. The others write none.
- Backups have no SQLite-only payload. `payload.go:70-72` refuses any driver but SQLite
  today. R3 ports the replica pattern's PostgreSQL snapshot (one transaction, under the
  `backup-run` lease), and the Restic bulk reads blobs from the shared storage.

### In-memory state

Every row is per process today. On replicas each must be shared, or a request that lands on
another replica sees none of it. R4 moves each into PostgreSQL, the replica pattern's way
(atomic upserts and unique keys with indexed expiry, removed by the elected worker). SQLite
keeps the in-memory versions, as the base does.

| State | Defined | Class | Multi-tenant (R4) |
|---|---|---|---|
| WebDAV lock table | `dav/locks.go:22-33` (`webdav.NewMemLS`, and a random token key per process) | Keyed by workspace ID, not by display name, so two orgs' `/My files/a.txt` never meet | A lock table with expiry. Tokens signed under a key derived from the deployment key. |
| Euro-Office thumbnail tickets | `server.go:58-59` | P, single use | A ticket table, spent with a conditional delete |
| Sign-in attempt windows | `server.go:57,60,202` | P, keyed by account and route | One atomic upsert per key, with database time setting the window (the replica pattern, "How shared security behaves") |
| Device-signature nonces | `devicesig.go:92-97` | P, per device | A table unique on (device, nonce), with expiry |
| Spent CAPTCHA challenges | `internal/auth/pow.go:114` | P, keyed by salt | A table unique on the salt (the base's) |
| KyPost replay cache | `kypost.go:105` | P, keyed by event ID | A database `syncauth.Replay`, keeping `Forget` for 429 and 5xx |
| In-process mutexes: the org poll (`orgsMu`) and the editor revocation sweep (`revokeMu`) | `server.go:48-49` | P | The elected worker (R3). `orgActive`'s one synchronous poll may still run on any replica: `ApplyOrgs` applies only a newer revision (`tenancy.go:350-352`), and R3 makes its `orgs_since` write monotonic. |
| Per-IP buckets | `allowPerIP`, `server.go:309` (the same `attempts` map) | P, keyed by route and IP | Shared with sign-in attempts |
| Search vocabulary | `search/vocab.go` | X, above | R2 |

## Isolation

### Where the org enters every query

Almost every access decision goes through two SQL fragments. `rankSQL` (`access.go:17-23`)
gives a user's rank on a workspace, and `itemRankSQL` (`:33-46`) raises it by shares and
organisation links. `authorize`, `authorizeItem`, `itemRank`, `mayShare` and
`ServiceToken` all use them (`store.go:164-180`, `access.go:51-78`, `shares.go:69-83`,
`service.go:43-53`). So:

1. **Rank.** Both fragments gain one condition: the workspace's `org_id` equals the user's,
   and that org is `active` and `enabled` in `drive_orgs`. A user then holds rank 0 on every
   other org's workspace and item, which `authorize` already turns into a refusal.
2. **Principal.** The inline `status='active'` checks on users (about 20 in production code,
   in `access.go`, `shares.go`, `store.go`, `apppasswords.go`, `devices.go`, `handover.go`,
   `sqlstore.go`) become one named fragment, `activePrincipal(u)`: the user is active and
   the user's org is active and enabled. Every credential path reads it, as T's
   `active_principals` does. Inactive-org answers are the same as an inactive user's today.
3. **Lookups outside rank.** These name users, groups or workspaces without going through
   rank, so each gains an org filter equal to the caller's org:

   | Lookup | Where | Today | Multi-tenant |
   |---|---|---|---|
   | People picker | `shares.go:271-280` | Searches every active user on the install | The caller's org only |
   | Share principal name | `shares.go:99-106` | Any active user or any group by ID | The workspace's org only. Otherwise the same answer as a missing ID. |
   | Grant a group | `store.go:349-374` | Any existing group ID (FK only) | The workspace's org only, plus the trigger |
   | Handover target | `handover.go:85`, `:120-139` | Any user or shared workspace | The source workspace's org only |
   | Workspace name free | `workspaces.go:17-29` | Install-wide | Per org. Otherwise two orgs' suite groups called "Family" or "Team" become "Family (2)", which reveals that another org has one. |
   | Suite group members | `suitegroups.go:211-227` | By `sub`, any account | The group's org only (see Identity binding) |
   | Open an organisation link | `links.go:119-162` | Any active user | The link's org only (D6) |
   | Shared with me | `shares.go:217-235` | Joins shares and links install-wide | Through rank, unchanged once item 1 holds. The trigger on `drive_link_users` backs it. |
   | Admin directory and audit | `drive_handlers.go:42-43` | The whole install | The selected org (Admin surface) |

4. **Platform workers.** Retention, workspace purge, orphan sweeps, blob sealing and upgrade,
   suite group reconcile, the search indexer and expiries read across orgs, as today
   (`drive_retention.go:62-100`). They reach content only by row ID, never on a user's
   behalf, and every audit row they write is stamped with the row's own org. Retention and
   workspace purge skip orgs that are not `active` (D11).

5. **Loads by ID.** Rank alone is not enough to answer like a missing ID. Some paths load
   a row by ID first and authorize second: `resource` (`shares.go:48-57`), `File`
   (`store.go:464`), and the in-transaction loads in move and copy (`move.go:37`, `:124`).
   For such a path, "exists but denied" and "no such row" can give different answers. In
   multi-tenant mode each of these loads joins the row's workspace and requires the
   caller's org, so another org's row is "no rows" and takes the same branch as a random
   ID. As built (step 3a), `resource`, `File` and `MoveFolder` do this, since each returns
   or branches on what it loaded. The file loads in `moveFile` and `CopyFile` do not:
   `MoveFile` loads through `File` first, and rank refuses the next statement with the same
   error and nothing returned, so an org filter there could not change any answer.

A cross-org ID then fails at the same point, and for the same reason, as a random one.
Today a missing item is usually `ErrDenied`, which is 403 (`move.go:38-39`,
`drive_handlers.go:111-113`), and sometimes `ErrNotFound`, which is 404 (`links.go:131`).
The test below compares the two answers instead of assuming 404.

### Triggers (second layer)

Created by one drive schema entry (appended to `schema.go:15`, append-only). On PostgreSQL
(R1) every trigger exists under the same name as a PL/pgSQL function. `org_id` is also a
foreign key to `drive_orgs(id)`, and the existence trigger stays, because a foreign key cannot
refuse a `deleted` org. Each trigger raises a message that starts `tenancy:`, so `asDenied`
(`tenancy.go:168`) maps it to `ErrDenied` on both backends.

- `org_id` existence (`BEFORE INSERT`) and immutability (`BEFORE UPDATE OF org_id`) on every
  **O** table. The existence check requires a `drive_orgs` row whose `status` is not
  `deleted`, so nothing can be written into a deleted org. That covers a late guest upload,
  a KyPost ticket, or a worker racing the purge.
- Single-tenant rows get `DEFAULT '<default org id>'` so the upgrade fills them in place.
  SQLite allows `ADD COLUMN … NOT NULL DEFAULT` with a constant. The shared schema entry
  serves both modes, so a multi-tenant database has the same column default. A multi-tenant
  database therefore never holds the default org's row in `drive_orgs`, as in T ("A
  multi-tenant install has no default org row"). An insert that forgets `org_id` hits the
  existence check and fails, instead of landing in the default org.
  `TestMultiTenantRefusesDefaultOrg` inserts into every **O** table without `org_id` on a
  multi-tenant database and expects each insert to fail.
- **Mode-only DDL.** The appended drive schema entry is mode-agnostic: the same columns,
  defaults and triggers for both modes. Nothing in it depends on the mode, so a
  single-tenant upgrade runs exactly what every install runs.
  - DDL only multi-tenant needs lives in one separate function, `initMultiTenant`. Today
    that is the partial unique index on `users(sso_provider, sso_subject) WHERE
    sso_provider='kysignon'`.
  - It runs once, in the transaction that first records `tenancy_mode=multi` on an empty
    database (D1), and writes a `tenancy_multi_ddl` version to `server_settings`.
  - No migration calls it. A single-tenant database can never be switched to multi
    (D1), so it never runs on an upgrade, and the non-unique `idx_users_sso`
    (`migrations.go:50`) stays as it is on single-tenant installs.
  - Later multi-only DDL appends a numbered step to `initMultiTenant`. Each step runs only
    on multi-tenant databases, at start, while the stored `tenancy_multi_ddl` version is
    below that step.
  - A test upgrades a single-tenant database that holds duplicate `kysignon` subjects and
    expects success.
- Same-org checks (`BEFORE INSERT` and `BEFORE UPDATE`) on `group_members`,
  `drive_personal_workspaces`, `drive_grants`, `drive_shares` (user and group principals),
  `drive_link_users` and `drive_suite_groups`.
- D8's blob check on `drive_versions`: refuse a new row whose `blob` is already named by a
  version whose file's workspace is in another org.
- `drive_files` and `drive_folders` changing `workspace` (move, `move.go:78`; handover) must
  stay in one org.

Each raises a message that maps to the store's existing refusal (`ErrDenied`), the way the
name-clash triggers map to `ErrConflict` (`schema.go:97-106`).

### Tests

- `TestEveryTableIsClassified` reads both catalogues (`sqlite_master`, and
  `information_schema.tables` on PostgreSQL, R1) and requires each table to appear in
  exactly one of `orgOwnedTables`, `derivedTables` (each with its parent FK) or
  `platformTables`. A new table with no class fails the build (as in T).
- `TestOrgOwnedTablesHaveOrgID` requires `org_id NOT NULL` and both triggers on every **O**
  table, and on PostgreSQL the foreign key too. `nullableOrgID = {"audit_records",
  "drive_events"}` are the only exceptions.
- `TestBackendsHaveTheSameColumns` (as T's) requires the same drive tables, columns and
  trigger names on both backends. From R1, every drive, tenancy and cross-org test runs on
  both.
- `TestOrgSQLNamesOrgID` is a go/ast scan of SQL string literals in `internal/drive`,
  `internal/store` and `internal/api`. A literal that names an **O** table must also name
  `org_id`, call `rankSQL`, `itemRankSQL`, `activePrincipal`, `sameOrg`, `userOrg` or
  `workspaceOrg`, or have its declaration on an allowlist with a reason (as KyIdentity's
  scan does). **D** tables are left out: they reach their org through a parent the caller
  was ranked on, and scanning them would flag nearly 400 by-ID statements, which would make
  the allowlist meaningless.
- `TestCrossOrgMatrix`, differential, in the style of the route-table tests in
  `internal/api`:
  - Orgs A and B each have two members, a suite group workspace, files, folders, a share,
    an organisation link, a guest link, an app password, an agent token, a device and a
    service token. The staff org has a staff admin.
  - For every `/api/drive/*`, `/dav/*` and `/mcp` route and every MCP tool, call it as each
    A principal (session, app password, device, agent token, service token) twice: once with
    a random UUID that never existed, once with B's real ID.
  - Require the same status and the same body (IDs masked) for both, and B's rows and blobs
    unchanged. A cross-org ID that answers differently from a missing one fails the test,
    so does a success.
  - Open B's organisation link token as an A member: same answer as an unknown token, and
    no `drive_link_users` row.
  - Search as A for a word only B's files hold: no result, and `pending` counts A's files
    only.
  - Try every same-org trigger with direct SQL: each refuses.
  - Copy, move and handover from A to B: refused at the store, and again at the trigger with
    authorization bypassed in the test.
  - Run in both modes. Single-tenant has one org, so the cross-org half is skipped and the
    rest of the suite must pass unchanged.

## Identity binding

### Sign-in

1. The callback (`sso_handlers.go:87-162`) verifies the ID token as today (`oauth.go:86-104`,
   `sso` `AGENTS.md`). `claimsFromIDToken` (`oauth.go:145`) also reads `org_id`.
2. Multi-tenant: no `org_id` is refused (point 1). An unknown org gets one synchronous
   `/api/suite/orgs` poll. If the org is still unknown, not `active` or not `enabled`, the
   sign-in is refused, with no session.
3. `DirectorySubject` (`sso_handlers.go:119`) finds the account by `sub`. A known account
   whose `org_id` differs is refused (point 3), audited as `tenancy.org_mismatch`, and no
   session is issued.
4. An unknown `sub` is provisioned (D5) through `ApplyDirectoryUser`
   (`sso_handlers.go:121-124`), the only write path for directory input
   (`internal/store/AGENTS.md`), now with `org_id`. The role is never taken from the token
   (`sso` `AGENTS.md`): new accounts are `user`.
5. Then today's `IssueSSOSession` (`sso_handlers.go:148`).

Step-up (`finishSSOStepUp`, `sso_handlers.go:189-221`) re-checks the account's `org_id`
against the step-up token's.

### Signed webhook

- Today `/api/sso/kysignon/sync` verifies a hex HMAC of the body (`kysignon.go:76-90`,
  `sso_handlers.go:223-255`) and reads `KySignOnSyncPayload` (`kysignon.go:57-65`), which
  has no org.
- Checked on 2026-11-20 (KyIdentity `origin/master` `49e8aa6`): the two sides do not
  interoperate, so the receiver has never worked against KyIdentity's suite webhook.
  KyDrive is documented to pair by SCIM (`docs/PERMISSIONS.md:13`).
  - KyIdentity signs with `syncauth.Sign` (KyIdentity `internal/sync/sync.go:582`): `v1=`
    and an HMAC over the timestamp, event type, event ID and the body's SHA-256. KyDrive
    expects a bare hex HMAC of the body.
  - KyIdentity sends a SCIM user resource (KyIdentity `internal/sync/sync.go:112-125`), with the event type and time
    in headers. KyDrive parses its own `event`/`timestamp` body.
  - KyIdentity already adds `org_id` to suite webhook bodies in multi-tenant mode
    (`internal/sync/sync.go:466-468`). No KyIdentity change is needed.
- The owner chose to fix this ahead of PR 4, in both modes: #154 makes the receiver verify
  with `syncauth.Verify`, read the SCIM resource and order events by its `meta.version`
  revision, as KyMessage's receiver does.
- Multi-tenant (PR 4) then adds `org_id`, which T authenticates through the signature (T
  "Outbound sync").
  - No `org_id`: 400.
  - A known `sub` with another org: refused and audited (point 3).
  - `user.created` for an unknown `sub`: creates the account in that org.
  - Events are ordered by revision, as #154 leaves it (`sso` `AGENTS.md`).

### Back-channel logout

`VerifyLogoutToken` (`backchannel.go:24-50`) also reads `org_id`. Multi-tenant: no claim is
400. With `sid`, the sessions ended are those whose account is in the claimed org. With `sub`
only, the account's org must match (`sso_handlers.go:274-282`). Because `sub` is globally
unique and `users.org_id` is immutable, a mismatch means a KyIdentity bug. It is logged as an
alert. Logouts are not refused for it, since a logout only takes access away.

### Suite groups

- Single-tenant mode reads the full suite group list. Multi-tenant mode uses the elected
  bulk `GroupChanges` consumer ([SUITE.md](../../SUITE.md)). Stage the page with its cursor
  and restore generation before applying changes. A different restore generation invalidates
  old staging but never implies archive.
- Apply only to active, enabled orgs with a fresh mirror in a served cell. Stage changes
  before the org is mirrored and keep unresolved subjects until local provisioning. A known
  foreign org is not staged; a group or subject in another org is never granted access.

### Local accounts

- The bootstrap and recovery local administrators are in the staff org (D9). Only those
  active local administrators can use the hosted password API. It retains the login limits,
  CAPTCHA and existing password replacement/step-up rules, with a required audit write before
  session issuance. Hosted web sign-in offers only KyIdentity. See `docs/PERMISSIONS.md`.
- **Seeding the staff org.** On the first start of an empty multi-tenant database, before
  bootstrap creates its administrator, KyDrive inserts one `drive_orgs` row for
  `KYDRIVE_STAFF_ORG`: `active`, `seeded=1`, no storage limit. That row exists before any
  poll, so the administrator can be created while KyIdentity is unreachable, and the
  `users` insert passes the existence trigger.
  - The row is sticky. The poller never updates the `seeded` row, so the staff org is
    always `active` locally, and there is no recovery command to fight the poll.
  - KyIdentity still decides staff access where it matters: a directory staff account
    needs a fresh ID token to sign in, and KyIdentity refuses one for a suspended org
    (T `active_principals`). So the sticky row keeps only the local recovery
    administrator working during a KyIdentity-side problem, which is what it is for.
  - If a poll reports the staff org as anything but `active`, KyDrive logs an alert and
    changes nothing.
  - The staff org gets no storage pool check (staff hold no customer content).
  - `KYDRIVE_STAFF_ORG` is recorded at first start and immutable (question 2). An
    ID token whose `org_id` equals it is a staff account like any other.
  - Startup refuses a `KYDRIVE_STAFF_ORG` that is not a canonical UUID, or that equals the
    default org ID (`00000000-0000-0000-0000-000000000001`). Otherwise the staff row would
    be seeded under the default ID, and an insert that forgets `org_id` would land in the
    staff org instead of failing the existence trigger (Triggers). A config test covers
    both refusals.
- `set-directory-role -role admin` is refused for an account outside the staff org.
- `ApplyInstaller` (installer channel) is refused in multi-tenant mode, as in T.

### KyDrive-issued credentials

| Credential | Resolves at | Org from | Multi-tenant change |
|---|---|---|---|
| Browser session | `session.go:100-112` | the user row | `activePrincipal` |
| WebDAV app password (Basic) | `apppasswords.go:220-236` | the user row | `activePrincipal` |
| Agent token (`kya_`, `/mcp`) | `apppasswords.go:241-248` | the user row | `activePrincipal`. A folder limit stays inside its workspace, so inside the org. |
| Device token (`kyd_`) | `devices.go:210-261` | the user row | `activePrincipal`. Revoked and wipe answers unchanged. |
| Service token | `service.go:43-53` | its workspace, through `authorize` | Workspace's org must be active (rank, item 1) |
| Guest link | `guest.go:155-182` | creator and workspace, through `guestRights` | Creator through `activePrincipal` and rank, so a suspended org's guest links stop |
| KyPost upload ticket and viewing copy | `drive_peer_tickets`, `drive_view_copies` | the owner row | `activePrincipal` at each use |
| Editor session (Euro-Office) | `drive_editor_sessions` | file, through workspace | Revoked when an org stops being `active` (Lifecycle) |

Device linking (`POST /api/devices/approve`, `internal/api/devices.go:29`) needs a signed-in session with
step-up, so a device takes the approving user's org and can never change it.

## Drive specifics

### Per-org data keys (multi-tenant, D14)

- **Today.** A KYB2 blob is an age file whose one `kydrive` stanza wraps the random per-file
  key under AES-256-GCM with HKDF-SHA256(deployment key, stanza salt, binding)
  (`sealed.go:19-23,75`). Names use HKDF keys `kydrive:name` and `kydrive:name-hmac`
  (`names.go:26,30`), and the search index uses `kydrive:search-token`, `-doc`, `-check` and
  `-vocab` (`search/index.go:61-73`). All of them come from the deployment key.
- **Org keys.** A new table, `drive_org_keys(org_id PRIMARY KEY REFERENCES drive_orgs,
  kek, wrapped, created)`, holds one row per org. The org key is 32 random bytes, created in
  the transaction that first records the org (the poll, or the staff org's seed). `wrapped` is
  AES-256-GCM under HKDF-SHA256(deployment key, "kydrive:org-kek"), with a random nonce and
  the additional data `kydrive:org-key:<kek>:<org_id>`, so a row copied onto another org fails
  to open. `kek` is 1, the deployment key. It leaves room for a later rewrap, such as a
  deployment-key rotation or a two-part KEK with KyIdentity, without re-sealing a file.
- **Blobs and caches.** In multi mode the stanza is `kydrive-org`, with the org ID and the
  salt as arguments. It wraps the file key under HKDF-SHA256(org key, salt,
  `kydrive:kyb2:org:<org_id>:` + binding), and the KYB2 framing is unchanged. The stanza
  names its org, so a platform worker reading by blob ID (sealing, thumbnails, text) picks the
  key without a lookup. The org is in the binding too, so a blob opened under the wrong org
  fails authentication. Multi mode refuses a `kydrive` stanza, and single-tenant mode
  refuses a `kydrive-org` one. View copies, staging segments, thumbnails and text are sealed
  the same way, under their blob's org.
- **Names.** The name and name-HMAC keys are derived from the org key. The same name in two
  orgs then has two different `name_hmac` values. Uniqueness is per workspace, inside one
  org, so nothing else changes.
- **Search.** The token, document and check keys and the sealed vocabulary become per org,
  and the index's rows carry `org_id`, so a purge deletes an org's index by org ID without its
  key (Lifecycle, `deleted` step 4).
  An org's term hashes then cannot be linked to another org's, which narrows the residual
  risk "The search index". The index is one sealed object per org (R2, question 14).
- **Runtime.** Unwrapped org keys sit in a bounded in-memory cache on each replica. A key
  is evicted when its org leaves `active`, and dropped at once when the org is deleted.
  Every replica already has the deployment key (D13), so every replica can unwrap.
- **Single-tenant** keeps the deployment-key scheme and has no `drive_org_keys` row. Its
  blob, name and index bytes are unchanged byte for byte (`TestTenancyUpgradeKeepsEveryRow`
  and the other upgrade tests).

### Blob storage

- **Layout.** Flat, `<data>/blobs/<uuid>` (D8). Every new blob gets a fresh random ID
  (`blobs.go:21`). `BlobPath` accepts only a canonical UUID (`blobs.go:85-90`), so no path
  from a request reaches the filesystem.
- **Hosted PUT tail (owner, 2026-12-01).** An in-flight single PUT for a new sealed blob
  can race one identical PUT. Only S3 success allows the existing metadata/quota transaction;
  single mode, staging and multipart are unchanged. See [deployment](../../DEPLOYMENT.md)
  for delay, per-replica cap, logs and versioned-storage cost. Live improvement is unproven.
- **No content addressing.** The SHA-256 digest is stored on the version (`blobs.go:59-74`)
  but never used as a name or a lookup key. Thumbnails and text are named by blob, "never
  by digest, so the cache cannot confirm what a file holds" (`thumbs.go:294-295`). Two orgs
  uploading the same bytes get two blobs, so nothing can be learned by uploading a guess.
- **Sharing a blob.** Only copy shares one between files (`move.go:116-135`). It needs read
  on the source and editor on the target, both through rank, which item 1 limits to one org.
  Move across workspaces needs manager on the source (`move.go:44-47`). D8's trigger refuses
  the cross-org case even if both checks were bypassed.
- **Reading a blob.** Download, preview, zip, DAV, MCP and the editor all load the file row
  through an authorized store call first (`drive_handlers.go:432`, `drive_zip.go:49`,
  `dav.go:122`). The only blob reads that skip a user are platform workers, by blob ID.
- **Removal.** Unchanged: metadata commits first, then `RemoveBlobs` deletes blobs the
  transaction found unreferenced (`workspaces.go:242-263`, `blobs.go:93-108`). The hourly
  orphan sweep catches the rest (`blobs.go:113-148`).

### Sharing and links

| Path | Single-tenant | Multi-tenant |
|---|---|---|
| Share to a person or group (`drive_shares.go:15`, `shares.go:118`) | Any active user or group | Same org only: picker, principal lookup and trigger |
| Workspace grant (`drive_handlers.go:45`) | Any group | Same org only. In practice only suite group workspaces have grants (D10). |
| Organisation link, create and open (`links.go:29`, `:119`) | Anyone signed in to the install | Anyone signed in to the link's org (D6). An opener from another org gets `ErrNotFound`, the same as an unknown token (`links.go:131`). No `drive_link_users` row is written. |
| Guest link (`guest.go:51`, public routes `internal/api/guest.go:30-32`) | Anyone with the token, mandatory expiry, optional password | Unchanged: the one deliberate public path. It stops while the creator's org is not `active`. Guest upload counts against the creator's org pool (`guest.go:303-330` publishes through `publishTX`). |
| KyPost guest link (`guest.go:60-65`) | Per-user switch | Unchanged, same org rules |

UI copy: in multi-tenant mode an organisation link was to be called a **Household link**
(owner, question 8). "Shared link" was considered and rejected: guest links are shared links
too, so it would suggest the link reaches people outside the org. Business plans make
"Household" wrong for some orgs, so the name is reopened as question 16.

### WebDAV, desktop sync and AI agents

- **WebDAV** (`/dav/`, `server.go:533`; `internal/api/AGENTS.md` `/dav`) authenticates with
  HTTP Basic and an app password, or a device bearer token, never a cookie.
  - The username is the account's username, which is the globally unique email, so one
    shared host name works for every customer.
  - The user's org bounds the namespace: `WorkspaceNames` (`dav/fs.go:128`) lists only
    workspaces the user can read.
  - Locks are keyed by workspace ID (`dav/locks.go:22-24`).
- **Desktop sync** (`kydrive-desktop`, unreleased) uses device tokens. It links by browser
  approval with step-up (`internal/api/devices.go:29-31`) and reads the per-workspace change feed and
  snapshot (`drive_changes.go:14-15`). Both go through rank.
  - A suspended org's device gets `ErrOrgNotActive` (403 `org_not_active`), never the wipe answer.
  - Unverified: that the desktop client keeps its local copy on a plain 401.
- **MCP agents** (`/mcp`, `server.go:488`) use agent tokens, run every tool as the user
  (`internal/api/AGENTS.md`, "MCP tools"), and are limited by rank.
- None of these channels names an org, and none can.

### KyPost and other peer payloads

- **KyPost signed routes** (`server.go:339-343`) are verified with `syncauth` under the pair
  secret (`kypost.go:277-299`). Their body names `{sub, issuer}` only (`kypost.go:239-241`),
  and `kypostAccount` resolves the account by `sub` (`kypost.go:330-349`).
  - Multi-tenant: every body also carries `org_id`. A missing one is 400 `bad_body`.
  - `kypostAccount` refuses an account whose org differs, with the same `404 no_user` an
    unknown subject gets, and audits it.
  - The pair secret is per pair, not per org (T "Suite directory", `/api/suite/peer`).
    That is acceptable because both sides are platform-run, and the org check limits what
    a stolen secret reaches to orgs whose subjects it can name.
  - This is a KyPost change too (`docs/KYPOST.md` is the shared contract; both sides change
    together, `docs/AGENTS.md`).
- **Upload tickets and viewing copies** (`kypost.go:535-600`, `viewcopies.go`) are bound to
  their owner when issued (`drive_peer_tickets.owner`, `drive_view_copies.user_id`), so
  they carry the owner's org. They add bytes through `fits` (`peer.go:141`,
  `viewcopies.go:91`) and count against the org pool.
- **Picker and fetch** (`suite_pick.go:38-39`, `kypost.go:486`): a pick is made by the
  signed-in user in KyDrive's own page, and fetch re-checks the user's rank
  (`access.go:186-205`). Both stay inside the org.
- **Suite apps** (`GET /api/suite/apps`, `server.go:337`, `suite_apps.go:44-60`) asks
  KyIdentity with the user's `sub`, and T scopes the answer to that user's org. No change.
- **Euro-Office** is the other peer. Its JWT and callbacks are install-wide
  (`internal/editor`, `drive_handlers.go:89-91`), and a document key resolves to one file.
  No org travels to it or from it, and none needs to. The document server sees every org's
  plaintext while editing (residual risk, as today: root `AGENTS.md` "not end-to-end").

### Quotas

Amended 2026-11-23: the pool is the org's across every suite app, held by KyIdentity (D7).
The contract is KyIdentity's `POST /api/suite/storage` (T #290, `docs/SUITE-DIRECTORY.md`,
"Storage pool"): an app reports what it stores and receives a headroom grant.

- **The contract, as KyDrive uses it.**
  - KyDrive sends, per org, `{org_id, used_bytes, seq, want_bytes}`, up to 500 orgs per
    request, as its suite client. `used_bytes` is `drive_bytes` below.
  - The answer per org is `ok` with `ceiling_bytes` (its usage plus the grant),
    `ttl_seconds` (900), `pool_bytes`, `org_used_bytes` and `over_since`; or `stale` with the
    `seq` and grant KyIdentity has stored; or `unknown_org` (not listed for KyDrive, deleted,
    the staff org, or unknown).
  - The grant is at most `want_bytes`, what the pool leaves after every app's usage and every
    other app's grant, and `min(pool / 8, 64 GiB)`. It is 0 while the org is not `active`,
    KyDrive is turned off for it, or it is over its pool.
  - KyDrive stores `ceiling_bytes` and the grant's expiry, which is 900 s after KyDrive
    **sent** the request, on the org's `drive_orgs` row.
  - `/api/suite/orgs` also carries `storage: {pool_bytes, over_since}`, which the poll keeps
    for the admin views.
- **What KyDrive counts.** One figure per org, `drive_bytes`:
  - Included: the `size` of every row in `drive_versions` in any workspace of the org, plus
    every live viewing copy (`drive_view_copies.size`). That is today's `usedBytes`
    (`store.go:676`) summed over the org.
    - Old versions and trashed files count until they are purged.
    - A copy counts again, since each file version counts.
    - A vault version counts its ciphertext size, which is what is stored.
    - A hosted file upload reserves its declared size when the session opens (schema 45).
      It is charged once, not per chunk. Publication consumes the reservation and creates
      the version atomically, subject to authorization, revision and current grant checks.
      Cancellation or expiry cleanup releases the reservation. A session stops accepting
      requests after 24 h; the hourly sweep releases expired, unclaimed reservations. An
      active completion can retain its claim. See [hosted upgrade](../../DEPLOYMENT.md#hosted-object-storage-and-cells-end-to-end-test-builds-only)
      for pre-upgrade sessions and replica compatibility.
  - Not counted:
    - staging objects separately from the declared-size reservation;
    - thumbnails, text caches and the search index, which are derived and rebuildable;
    - the sealing overhead of KYB2;
    - the storage provider's backup copy.
- **The check.** In `fits`, inside the write transaction, for a write whose net change to the
  org is n bytes:
  - n > 0 passes only if `drive_bytes + n <= ceiling_bytes` and KyIdentity answered a report
    within the last 24 h (Failing closed), read from the org's `drive_orgs` row in the same transaction;
  - n <= 0 (a move or handover inside the org, or anything that frees bytes) always passes,
    even for an org already over its pool (Downgrade).
  - **Concurrency.** On PostgreSQL every transaction is serializable (R1a as built, `qmark`),
    and `fits` takes no row lock. It covers both checks:
    - the org pool, since `drive_bytes` is read in the write's own transaction, so two
      KyDrive writes on any replicas cannot both take the last bytes;
    - the single-tenant per-workspace quota, which PostgreSQL installs have since R1.

    `TestConcurrentPublishesKeepTheQuota` races eight uploads with room for one against the
    workspace quota on both backends; step 5 adds the same test for the org pool. On SQLite
    the one writer serialises them, as before.
  - **Serialization aborts.** The pool read is a sum over the org's rows followed by an
    insert into them, so two byte-adding writes in one org conflict under serializable
    isolation, and PostgreSQL aborts one of them (SQLSTATE 40001) even when both fit.
    `qmark.Retry` reruns every drive transaction on that error, up to 250 times with a random
    pause (R1a as built), so the write succeeds, only later.
    - Step 5's tests: twenty uploads in one org with room for all of them all succeed, and
      uploads in two orgs at once all succeed.
    - The capacity measurement (question 6) records the retry rate at a Business org's
      concurrency.
    - If retries prove costly, the fix is a per-org usage row updated in the write's
      transaction, with the hourly reconciliation correcting it; not built until then.
  - The check uses the org's net change. Bytes that move between two workspaces of one org
    change nothing, so an over-pool org can still move files and receive a handover.
  - Every path that adds bytes ends there:

  | Path | Call |
  |---|---|
  | New version: upload, DAV `PUT`, MCP `write_file`, new document, editor save, copy, guest upload | `publishTX` (`store.go:630-640`), from `store.go:494,602`, `sessions.go:316`, `move.go:132`, `guest.go:319` |
  | Resumable upload, reserve at start and transfer at publish | `startUpload` then `publishTX` |
  | Move to another workspace | `move.go:63`. Inside one org the net change is 0, so the org check always passes. The single-tenant workspace check is unchanged. |
  | Handover | `handover.go:139`. Same as move: net 0 inside one org. |
  | KyPost upload ticket | `peer.go:141` |
  | KyPost viewing copy | `viewcopies.go:91` |

  The only `INSERT INTO drive_versions` is in `publishTX` (`store.go:664`), and the only
  `INSERT INTO drive_view_copies` is behind `fits` (`viewcopies.go:91-105`). The quota test
  asserts both by source scan, so a new byte-adding path cannot skip the check.
- **Reporting.** The elected worker (R3) reports to KyIdentity, as the contract asks:
  - about every 60 s for each org whose `drive_bytes` changed;
  - at once when half an org's grant is used, so a busy org asks for more before it runs out;
  - at least once per `ttl_seconds` for every org holding a grant, so no grant lapses while
    the org is in use (`want_bytes: 0` releases one KyDrive no longer needs);
  - at once after a purge or a restore.

  `want_bytes` is what KyDrive expects to add before the next report: 1 GiB, or twice the
  last minute's growth when that is more, within the contract's cap.
- **Sequence.** `seq` comes from a PostgreSQL sequence per org, `drive_orgs.report_seq`,
  raised in the transaction that sends the report, never from a clock, as the contract
  requires. A capsule restore rolls it back, so KyIdentity answers the next report `stale`
  with the `seq` it has stored. KyDrive then sets its sequence above that and reports again
  at once. A restore therefore costs one extra round trip per org, never a lost report.
- **Failing closed.**
  - An org whose last answer leaves no room, or is `unknown_org`, refuses writes that add bytes
    with `ErrQuota`. Reads, moves, deletes and exports keep working.
  - Amended 2026-12-22 by the owner, for every app: when KyIdentity cannot be reached, the last
    ceiling it gave counts for 24 h after the last report it answered, by the database clock;
    it was the grant's 900 s. Uploads are accepted up to that ceiling, not beyond it. A lower
    or withdrawn ceiling that arrived applies at once and no older answer replaces it (answers
    are matched by `seq`), and a suspended or deleted org is refused as always. After the 24 h,
    writes that add bytes answer 503 until a report is answered. `ttl_seconds` still decides
    when KyDrive renews. The 24 h assume KyIdentity's 900 s grant; a shorter one ends them up to
    15 minutes sooner. An org's stored bytes can therefore pass its pool by at most the
    headroom KyIdentity hands to another app meanwhile, which the owner accepts.
- **No cross-app overshoot, outages aside.** A grant reserves its bytes in KyIdentity until the app's next
  report replaces it. Two apps writing at once each fill only their own grant, so together
  they cannot pass the pool. The cost is that room another app holds is unavailable to
  KyDrive until that app reports.
- **Downgrade** (the owner's over-pool rule of 2026-11-23). A Business pool is 30 GB per paid
  seat (`max_seats`), so lowering the paid seats can leave the org over its pool, and so can a
  plan change. KyIdentity then answers with a grant of 0 and sets `over_since`. Lowering the pool below usage deletes nothing. Writes are refused until
  usage drops. Reads, trash, purge, moves and handover keep working. The warning before a
  seat change is KyIdentity's. A test lowers the pool below usage and expects a move and a
  handover to succeed and an upload to be refused.
- **As built (step 5, pool enforcement; `internal/drive/pool.go`, schema 30).** The check,
  the counting, reporting and failing closed are as above, with two changes that follow
  KyIdentity's contract (T "The check an app makes", "After a restore") and KyCalendar's:
  - **Sequence after a restore.** KyDrive never moves its own sequence above a `stale`
    answer. It keeps the grant it holds until expiry and stops reporting that org; the
    operator runs `storage-seq -org <id> -past <seq>` (`docs/RESTORE.md`). The restore reset
    drops every grant.
  - **Unanswered report** (amended 2026-12-22). For 10 s after a report is frozen, the time its
    request can take, growth stops at the frozen snapshot, so the grant its answer replaces is
    not spent twice. A report unanswered for longer is an outage: the last ceiling counts again,
    for 24 h after the last answered report. The unanswered report is sent again unchanged, so
    an outage has that pause once. The 10 s count from the freeze, not from each time the report
    is sent: in an outage it is sent every 10 s, and waiting each time would stop uploads for
    the whole outage, against the owner's decision. The cost is a small, bounded overshoot. What
    was stored after those 10 s used the old ceiling, and KyIdentity can have given that room to
    another app when it answers the report; it is never past the last ceiling, and the next
    report counts it. The file API waits up to 11 s, which covers it; it retries
    the quota check, not the object write. Without any answer yet, or 24 h after the last one,
    growth returns 503 with `Retry-After: 10`. A write above the last ceiling returns 413,
    after at most about 20 seconds of 503 around a new report (until it is frozen, on the next
    pass, and for its 10 s; about 30 when KyIdentity does not answer at all, and 10 more for
    each further 500 orgs with a report to send). `unknown_org` returns 413 throughout. A failed
    batch ends its pass and the next pass begins after it, so an outage or a batch KyIdentity
    refuses never keeps the orgs past it from being reported. When KyIdentity is back it first answers the report from
    before the outage, with a ceiling that counts from what was stored then. A write that does
    not fit it gets the same 503, not 413, until the next report, due at once, is answered.
    Reads, moves, deletes and handovers are unaffected. A
    resumable upload that ends after the 24 h keeps its staged bytes and reservation and can
    complete once a report is answered, within its session's life. A `stale` answer is an
    answer: that org's grant ends at its own expiry.
  - **A database clock set back** (2026-12-22). A stored time further ahead than KyDrive ever
    writes, by more than 5 minutes, cannot tell how old it is: `orgs_fresh_until` over 24 h
    5 min ahead, or `grant_expires` over 20 min ahead. It counts as stale, so requests, or
    writes that add bytes, answer 503, never a refusal, until the next poll or report answer
    writes it again. A smaller step back lengthens the limits by its own size. This is accepted.
  - **Idle reconciliation.** The 10 s fast pass still handles due and unanswered reports. The
    60 s pass finds changed usage and half-expired or missing grants in one candidate query,
    then rechecks each candidate in the original serializable freeze transaction. An unreadable
    batch falls back to per-org reads so one org cannot block renewals for others. The cadence
    is unchanged.
  - **Hosted file API 413s** retain the human-readable `error` and include a stable `reason`:
    `storage_grant_exhausted` (existing retained and reserved bytes plus the write exceed the
    current grant), `storage_grant_missing`, `storage_grant_expired`, `upload_session_limit`
    (eight open sessions per user), `file_size_limit`, `chunk_size_limit`,
    `request_body_limit`, or `workspace_quota` for a workspace limit. A pending grant is still
    a retryable 503, not a quota refusal. In load tests, record the `reason`, request phase,
    and size; a proxy-generated 413 need not have this JSON field. Budget fixture capacity
    for retained versions and in-flight reservations across all apps, and cancel abandoned sessions.
  - The `seq` is a column, `drive_orgs.report_seq`, raised in a serializable transaction, not a
    PostgreSQL sequence object; one elected worker sends reports, and an overlapping one resends
    the same frozen report.
  - Not built yet: the admin views of `storage.pool_bytes`/`over_since` (the poll still mirrors
    `quotas.storage_bytes`), and `PeerFree` still answers KyPost from the workspace quota; the
    pool check refuses the ticket anyway.
- **Per-workspace quota** (`drive_workspaces.quota`, the 10 GiB My files default at
  `peer.go:24` and `store.go:276`, 1 GiB for suite groups at `suitegroups.go:18`) is not
  enforced in multi-tenant mode. The column stays for single-tenant, Enterprise included.

## Admin surface

`requireAdmin` checks `role='admin'` (`server.go:404-421`), and the store's `admin` check
also refuses service, device and peer contexts (`store.go:181-194`). In multi-tenant mode
only staff hold the role (D9). Administration grants no content access in either mode: "Administration does not bypass content grants" (root `AGENTS.md`), and rank gives
administrators nothing (`access.go:16`).

Each admin route gets a class, as T adds a `platform` flag. A route that names no class
fails the build.

| Class | Routes | Multi-tenant behaviour |
|---|---|---|
| **platform** | `GET /api/drive/status`; `GET /api/drive/erasure-status`; `/api/backup/*` (`server.go:362-370`); `PUT /api/settings/theme`; rate-limit networks (`server.go:375-376`); `GET/PUT /api/drive/trash-retention`; `PUT /api/drive/guest-links-policy`; `PUT /api/drive/device-policy`; `GET /api/settings/kypost` | Staff admins, with today's step-up where it exists. One setting for the whole install. Audited as platform events (`org_id` NULL). |
| **org** | `GET /api/drive/directory`; `GET /api/drive/audit`; `GET /api/drive/leavers`; `POST /api/drive/leavers/{workspace}/handover`; `GET /api/drive/deleted-workspaces`; `POST /api/drive/workspaces/{id}/restore` | Need `X-Ky-Org` naming an org in `drive_orgs`. Without it: `400 org_required`. Bound to that org only. A target or object in another org answers like a missing one. Every request writes `staff.read` or its existing audit row into that org's log, naming the staff account (as in T "Roles"). Single-tenant ignores the header and binds the default org. |
| **refused** | `POST /api/drive/workspaces`; `PUT /api/drive/workspaces/{id}/quota`; `PUT …/name`; `DELETE /api/drive/workspaces/{id}`; `PUT …/retention`; inbound `/scim/v2/*` | 404 (D5, D7, D10). Suite groups create, rename and archive shared workspaces. Quotas come from billing through KyIdentity. Per-workspace retention stays a single-tenant feature. |

- **Org selection.** Staff find an org by its ID or by a member's exact email (the local
  `users` table). `/api/suite/orgs` returns no names (T), so the UI shows the ID, and the
  member list once it is selected.
- **What staff see.** The org's directory (names, emails, groups), usage, workspace names
  and its audit. Never file names or content, because no admin route opens an item.
  - Residual: workspace names stay plaintext (root `AGENTS.md`), and for suite groups they
    are the org's group names, a Business team's included.
- **Handover** is the one content-moving staff action. It runs only within the selected org
  and is audited in that org's log. An erased member's shared files move automatically
  (see "A member erases their account, or leaves"); staff `Handover` remains for a member's
  files on request, within the org.

## Lifecycle

The poll (D3) applies a status change in one transaction per org, which also writes an audit
row (`tenancy.org_status`, platform and org log; platform log only for `deleted`, see
below). At most about 60 s pass between KyIdentity's
change and KyDrive's.

### `suspended`, `deletion_scheduled`, or `enabled: false`

Ordinary access follows the table below. Only an enabled `deletion_scheduled` org has the
separate verified export-only exception described under Export.

| What | Effect |
|---|---|
| Browser sessions | Refused through `activePrincipal` with 403 `org_not_active`, and kept (amended 22 Dec 2026, ky-launch#51). KyIdentity also sends back-channel logouts for every client session (T "Suspension", step 3); they carry `ky_reason: org_not_active`, which ends nothing. One without it, from an older KyIdentity, still deletes them. |
| App passwords, agent tokens, device tokens, service tokens | Refused at each use. Not revoked: a resume brings them back without re-linking every computer. Devices get 403 `org_not_active`, never wipe; on `/changes` and `/snapshot` 503 `unavailable` (amended 29 Dec 2026), so that a linked computer waits. |
| Editor sessions | Revoked in the status transaction (`RevokeUserEditors` for each of the org's users, as `internal/store/AGENTS.md` describes for revocation paths), so Euro-Office callbacks in flight are fenced. |
| Guest links, organisation links, KyPost tickets and routes, viewing copies | Refused, through the creator's or owner's `activePrincipal` |
| Suite group reconcile | Skips the org |
| Trash retention, version pruning (none at launch: D10), deleted-workspace purge | Paused for the org (D11). On resume, `drive_orgs.retention_after` is set to the resume time plus 14 days. Until then, retention, version pruning and workspace purge skip the org, so a customer whose trash aged during the suspension has two weeks to restore it. After that, the usual ages apply. A test suspends an org past its trash age, resumes it, and expects nothing purged until `retention_after`. |
| Data | Nothing changed or deleted, except that a member's erasure goes on while the org is suspended or KyDrive is off (D11) |

`resume` (back to `active`) needs no action in KyDrive beyond the status row. Sessions still
within their limits and long-lived credentials work again.

### `deleted`

A purge job runs from the hourly retention pass (`drive_retention.go:62`), on the elected worker (R3). It is idempotent:
each step deletes what is left, and `drive_orgs.purged` is set only after the last step. A
crash halfway repeats safely.

0. Revoke the org's editor sessions, in the transaction that records `deleted`. This is
   the same step as suspension's. Do not rely on an earlier transition: a poll can see
   `active` go straight to `deleted`, because `since=<revision>` returns only the latest
   state, and one missed intermediate status between polls is enough. Every move from
   `active` to any other status runs that step.
1. For each workspace of the org, today's purge steps in one transaction
   (`workspaces.go:242-264` and `removeWorkspace`, `:298-312`). Each collects the blobs it
   left unreferenced. Step 0 revoked the editor sessions, so the "undelivered drop" skip
   (`:235-241`) only waits for drops in flight to be delivered, as today.
   - This includes suite group workspaces, which today's purge keeps forever
     (`workspaces.go:216-217`), and their `drive_suite_groups` rows, which are otherwise
     never deleted (`schema.go:125-126`). The org's tombstone is what stops a reused ID.
2. Then every other **O** row of the org, users included. `DeleteUser` already ends the
   account's sessions and editor sessions in its transaction (`internal/store/AGENTS.md`).
   Derived rows cascade or are deleted by their parent.
3. After commit, `RemoveBlobs` for the collected blobs, and the view copies' blobs. The
   orphan sweeps then clear thumbnails and text within an hour (`drive_retention.go:86-95`).
   Staging is cleared by `ExpireUploads`.
4. The search index drops the org's refs on its next keep scan, and a full vocabulary
   rebuild is requested, so the org's words leave the sealed vocabulary. In multi mode
   (D14), each org has its own index object and vocabulary (R2, question 14). This step
   therefore deletes the org's `drive_search_index` row in the purge's transaction, then its
   index objects. It needs no key, and no keep scan or rebuild. Each replica drops its cached
   copy when it sees the org deleted.
5. In the transaction that sets `purged=1`, the org's `drive_org_keys` row is deleted
   and every replica evicts the key (D14). Any file the steps above missed is then
   unreadable: a leftover blob on the shared storage, an object version the storage kept, or
   a replica's cache. No step reads the org's data after this, step 4 included, since it
   deletes by org ID. An index object that a failed delete left behind, or a replica's
   cached copy not yet dropped, is sealed under the destroyed key, so nothing can open it any
   more. The orphan sweep removes leftover objects.
6. `drive_orgs` keeps the tombstone (`status='deleted'`, `purged=1`), and a platform audit
   row records the org ID and row counts per table, with no names.

Object storage (amended 2026-12-16, #303). Before step 5's transaction, the purge hides every
current object under the org prefix with plain deletes (delete markers). The hosted app key
may not delete versions, so the bucket lifecycle erases the hidden versions after 35 days.
`drive_orgs.storage_erasure_due` records that date (Unix seconds) once a hide that began after
the org's write fence (`purged_at` plus the fence below) finds no current object under the
prefix; every pass until then hides the prefix again. `drive_erasures.storage_erasure_due`
records it for a member erasure. The erasure's
blobs are recorded (`drive_erasure_blobs`) and removed on every pass. Each is confirmed no
longer current only after the write fence: no multi-tenant blob write may finish more than
2 hours plus 30 minutes after its request began. The erasure is dated once every blob is
confirmed, the member's upload staging (recorded in `drive_erasure_staging`) is confirmed
empty, no publish in its org from before the fence is unresolved, and an orphan sweep has
covered the fence. Upload chunks are fenced like blobs. Every S3 publish is recorded before it
is sent and cleared once confirmed (a database error refuses or fails it), so failed,
timed-out or interrupted S3 publishes are
recorded (`drive_unresolved_writes`), hidden before any date in their org and rechecked for
the lifecycle period; dated purged orgs' prefixes are rechecked every six hours until found empty after the date. A reappearing object
withdraws the dates it may affect and raises an alert, so every date is a conditional
lifecycle estimate. A storage failure
never holds back steps 5 and 6: the column stays NULL, and later passes retry the objects.
Platform staff read both through `GET /api/drive/erasure-status`.

A capsule restore brings back every org key it held. In multi mode the restore reset
(`ResetAfterRestore` today, the replica pattern's `prepareRestoredDatabase` in R3) therefore
sets every org other than the staff org to `suspended` and `orgs_since` to 0. Nothing is
served until the first full poll restores each org's real status, and an org KyIdentity
reports `deleted` is purged again, key included. KyIdentity's org record is the durable
tombstone.

The `org_id` existence trigger refuses any new row once `drive_orgs.status` is `deleted`
(see Triggers), during the purge and after it. That includes the two audit tables, whose
org rows the purge deletes with everything else.
- Every audit or event row written about a deleted org is a platform row instead: `org_id`
  NULL, with the org ID in `resource` or `details`. That covers the status change itself,
  each purge step and `DeleteUser`'s audit.
- The audit and event helpers (`event`, `store.go:195`, and the base audit writer) choose
  NULL when the row's org is `deleted`. So no purge transaction trips the trigger on its
  own audit row, and a retried purge does not fail for that reason.
- A test runs the whole purge against the triggers and expects `purged=1`, no org-stamped
  row left, and the platform rows present.

Copies of the org's
data stay in capsules and Restic snapshots until backup retention drops them (residual risk,
question 5).

KyDrive purges on `deleted` from `/api/suite/orgs` only. It does not depend on KyIdentity
also sending a `user.deleted` webhook per member. Unverified: whether T's `DELETE /orgs/{id}`
sends those.

### A member erases their account, or leaves

Owner decisions (question 12, amended 2026-11-23: "Delete everything and shared data").
A member's **shared** content passes to a successor and stays shared. Their other content is
deleted. Nothing any other member owns is deleted.

- **Triggers.**
  - **Delete everything:** a `syncauth`-verified `user.erased` webhook for a known `sub` in
    the same org, or that `sub` in `GET /api/suite/erased` (T #290, "`GET /api/suite/erased`").
    KyDrive reads the list from `since=0` after a restore, before serving again, so an
    erase a backup predates happens again.
  - **A member removed from the org:** T's `user.deleted` now means "disable" (T #290,
    "`user.erased`"), so it cannot tell a removal from a deactivation. Until T sends removals
    apart, only Delete everything moves or deletes anything (unverified: how T will mark a
    removal). A deactivated member's files never move, since KyIdentity can re-enable them;
    deactivation still revokes their credentials and guest links, as today.
  - Nothing else starts it. A member missing from a poll or a group list, or a poll that
    fails or is truncated, starts nothing, so it fails closed like D7 and question 4.
- **What counts as shared.** An item is shared if it, or a folder above it, has a share to a
  person or group or an unrevoked organisation link. The test reads the share records, not
  whether they work right now, so it answers the same whether or not KyIdentity deactivated
  the member first.
  - A deactivated owner's person and group shares are stopped, not deleted (root
    `AGENTS.md`), so they still count.
  - Deactivation does not revoke organisation links (root `AGENTS.md`), so a revoked one was
    revoked by its owner and does not count.
  - Guest links never count (owner decision, 2026-11-20). A file shared only with guests has
    nobody in the org who keeps it, so it is treated as unshared.
- **Shared workspaces are not the member's.** Suite group workspaces and shared workspaces
  belong to the org. The files the member put in them stay where they are, with every grant,
  share and link unchanged. Only the member's own My files is affected.
- **Who receives each shared item.** For each topmost shared item in the member's My files,
  the successor is chosen among the org's other active members that the item's share records
  name: a person share to them, a group share to a group they belong to, or an organisation
  link they opened (`drive_link_users`). My files has no workspace grants, so no other record
  applies.
  Eligibility is read from those records, as "What counts as shared" is, and never from
  whether the shares work right now: KyIdentity may deactivate the owner before the erase
  arrives, which stops their shares but must not change who receives the item. Only the
  successor must be active. The role each record carries decides the order:
  1. the longest-standing member with manager rights on it (the "admin" of the owner's rule);
  2. else the longest-standing with editor rights;
  3. else the longest-standing with any access.

  "Longest-standing" is the earliest account creation in the org (`users.created_at`, then
  the account ID as a tiebreak), so the choice is deterministic and needs nothing from
  KyIdentity; the account holder rule and its new ask of T are withdrawn. An item that no
  other active member can reach is treated as unshared.
- **How it moves.** Each successor gets one "Handover from a removed account <date>" folder in
  their My files (until 2026-12-24 with the member's name, which an erasure must not keep), holding the items chosen for them, each with its whole subtree.
  A folder or an item whose name is taken there gets a number, so a name never stops an erasure.
  - This is a new store path, not today's `Handover`, which ends the leaver's shares and
    revokes their links (`handover.go:147-154`) and would remove the very access this keeps.
  - The new path moves person and group shares and organisation links with the items and
    makes the successor their owner and creator, so the members they were shared with keep
    their access. It changes no role and widens nothing.
  - Guest links do not survive: the path revokes them in its own transaction, as
    deactivation would, and never revives one. The successor can make a new one.
  - The successor sees the folder and can stop any of the shares or links.
- **Everything else is deleted.**
  - On Delete everything: at once, with every version, in the same purge as an org's
    (Lifecycle, `deleted`), including its blobs, caches and index rows. The member's own
    credentials, devices, links and vault memberships go too. A vault they shared stays with
    its other members, rotated as on any removal (vault spec).
  - Audit rows keep only the member's ID, as for an org purge.
  - The purge is idempotent and resumes after a crash, like the org purge.
- If the org has no other active member, nothing is shared within it, so everything is
  deleted.

- **As built (step 5, `internal/drive/orgpurge.go`).** Both purges run after every org poll
  on the elected worker, not only hourly, so Delete everything happens within about a minute.
  - Amended 2026-12-22: nothing is deleted for good on an old reading. Org purge, member
    erasure, trash, version and vault retention and the purge of deleted workspaces need a
    successful org poll within the last hour (`drive.OrgsPurgeAge`). The 24 h of question 4
    are for serving only. A longer outage pauses them, and the first poll after it, which
    brings any suspension made meanwhile, starts them again.
  - The org purge follows steps 0 to 3 and 6. Step 0 also revokes the org's viewing copies, and the last step waits until every opened copy's Euro-Office drop is acknowledged, so no viewer keeps a copy a purge dropped silently. Delete everything waits the same way for the member's copies. Step 4 (the search index by org ID) and step 5
    (destroying the org key) wait for R2's per-org index and step K. Until then, the org's
    words stay in the shared vocabulary until a rebuild.
  - The erase rule is as above. "The item's share records" are the records on the topmost
    shared item itself; a share deeper in it moves with it but does not choose its successor.
  - Unverified: KyIdentity's marking of a member removal (only Delete everything moves or
    deletes anything, as above).

### Export

- **Active members** can still download what their normal grants let them read, including
  folders as zips. The separate multi-tenant `GET /api/export` exports only their own My files.
- **Scheduled deletion** follows T's amended `export_only` claim (2026-11-23), replacing the
  earlier no-token exception. KyIdentity decides which members may receive the claim. KyDrive
  requires an existing account bound to the token's `(sub, org_id)`, still active locally,
  and a fresh, enabled `deletion_scheduled` org. It never provisions or reactivates a member
  for export and never turns the claim into an ordinary session, even if the org is active.
- **As built** (`internal/api/sso_handlers.go`, `internal/auth/session.go`): the separate
  `sessions.export_only` flag (migration 13) lasts at most one hour and retains logout's
  `sid`/`iat` binding. The callback redirects to `/api/export`. Only GET `/api/export`,
  GET `/api/auth/me` (with `export_only:true`) and POST `/api/auth/logout` authenticate.
  Ordinary Drive, editor, WebDAV, MCP, step-up and credential creation remain refused.
  Each request checks account/org state and freshness; losing export eligibility ends the
  session. Single-tenant installs ignore the claim, retain their existing response shapes
  and have no `/api/export` route.
- **Archive** (`internal/drive/export.go`, `internal/api/export.go`): one metadata snapshot
  of the member's My files only, including folders, trash and all retained versions.
  `manifest.json` records names, parent IDs, current revisions and version metadata;
  `files/<file ID>/<revision>/<current name>` holds the bytes without duplicate-name
  collisions. An empty account exports an empty manifest without creating a workspace.
  Shared workspaces and other people's shared files are excluded; staff and client-supplied
  IDs cannot expand the selection. The existing `KYDRIVE_MAX_ZIP_SIZE` cap counts every
  version's logical bytes before streaming. Missing/corrupt bytes or a failed session
  recheck before a version abort the stream, never produce a valid incomplete zip.
- **Evidence:** `TestExportOnlySessionAndPersonalArchive` proves the archive and route
  restrictions; `TestExportOnlyAdmissionAndLifecycle` covers mismatched/missing orgs,
  no provisioning, active/suspended/deleted/disabled/stale orgs, inactive/erased members,
  expiry and back-channel logout. `TestSingleTenantIgnoresExportOnlyClaim` pins single-mode parity.
- There is no staff export. Billing notices must explain the export window and the final
  deletion date. A suspended org without the restricted token remains unserved.

## Threat model

| Attacker | Goal | Defence |
|---|---|---|
| Member of org A | Read or change org B's files, folders, versions, shares or trash by putting B's IDs in `/api/drive`, `/dav` or `/mcp` | Rank (`rankSQL`, `itemRankSQL`) includes the org, so B's items rank 0 for A. The answer is the same as for a random ID. `TestCrossOrgMatrix` proves it on every route and tool, with every credential type. |
| Member of org A | Discover B's people or groups, or share to them | The people picker, principal lookup and grant are filtered to A's org. Same-org triggers on `drive_shares`, `drive_grants` and `group_members`. |
| Member of org A, holding a forwarded organisation link from B | Get B's file | `OpenLink` admits only B's members. A gets the unknown-token answer. A trigger on `drive_link_users` refuses the row anyway (D6). |
| Anyone with a guest link | Read the shared item | Intended: guest links are the deliberate public path. They expire (`guest.go:69`) and can have a password. They stop with the creator's access or org (`guest.go:155-182`). Unchanged. |
| Member of org A | Infer that B has a workspace or file name | Workspace names are free per org (`nameFree`). Search scores A's refs only. The vocabulary expands only words in A's refs. |
| Member of org A | Get B's blob, by copy, by move, or by guessing | Blob IDs are random. No route takes a blob ID. Copy and move need ranks in both workspaces. D8's trigger refuses a version naming another org's blob. |
| Malicious or buggy relying party, or a request field | Set or swap the org | The org comes only from the verified ID token, the `syncauth`-verified webhook or the suite directory (D12). The one exception, the staff org for local administrators, comes from operator configuration, not a request. `users.org_id` is set once and is immutable (trigger). A known `sub` with another org is refused (point 3). |
| Holder of a stolen KyPost pair secret, or a buggy KyPost | Act as org B's user for org A, or name a user in the wrong org | Every body carries `org_id`, and `kypostAccount` refuses a mismatch. Peer contexts can do only three narrow things (`access.go:85-103`). A stolen secret still reaches every user whose `sub` and org it can name: residual, as in T. |
| User of a suspended org | Keep working through WebDAV, the desktop client, an agent or a service token | `activePrincipal` on every credential path. Editor sessions are revoked. Within one poll (about 60 s). |
| Customer of org A | Fill the shared disk | The org pool in `fits`, failing closed. The resumable upload cap and the file size limit bound staging (`uploads.go:100`, `config.go:328`). |
| Customer of org A | Slow other orgs down: one database, one Euro-Office, one indexer | Per-user and per-IP rate limits, shared across replicas (R4). Replicas spread requests; the database, Euro-Office and the elected indexer stay shared. Residual (question 6). |
| A replica with other shared settings or another key | Serve with another issuer, another KyPost secret, or a key that cannot read the blobs | The shared-configuration fingerprint refuses its start and names the fields, never the values (R3). Multi mode refuses a key minted in the data directory (D13). |
| Holder of one replica's data directory | Decrypt customer files | In multi mode the directory holds no key and no blob (D13). |
| Reader of the shared file storage | Read customer files | Every blob, view copy, thumbnail, text cache and staging segment is sealed under its org's key and bound to its org and blob ID (D14). The org keys are in the database, wrapped under the deployment key, and neither is stored there. |
| A bug, or a swapped ID, that hands one org's blob or cache file to another | Read it | It opens only under its own org's key, and its binding names the org (D14). The org checks in Isolation come first; this is the cryptographic second layer. |
| Anyone replaying to a second replica | Reuse a KyPost event, a device signature, a CAPTCHA or a thumbnail ticket, or reset a sign-in window | Replay and limit state is in PostgreSQL, one unique key or atomic upsert per item (R4). The two-replica test sends each replay to the other replica (step 6). |
| Two replicas racing a job | Purge twice, or let two indexers write | One elected worker runs every job (R3), and every job is idempotent. The purge already is (Lifecycle, `deleted`). |
| Staff, or a stolen staff account | Read customer content | No admin route opens an item, and administration grants no rank (`access.go:16`). Handover stays within one org and is audited in that org's log. Staff do see the org directory and workspace names (residual, as in T). |
| Operator | Anything | Trusted with the database, the deployment key and the host. The server reads plaintext (root `AGENTS.md`), except inside an end-to-end vault (D15). Otherwise residual, unchanged. |
| Deleted customer | Have their data kept | The purge removes rows, blobs and caches, deletes the org's index rows and per-org vocabulary by org ID (multi mode, step 4), and destroys the org key, so anything it missed is unreadable (D14). A replica's cached index copy can outlive the key until it sees the org deleted, unreadable without it. A restore suspends every org until a full poll, and purges again what KyIdentity reports deleted. Backups keep the wrapped key and copies until their retention ends (residual, question 5). |

## Phased build plan

Each PR is shippable on its own, with single-tenant behaviour unchanged. `KYDRIVE_TENANCY=multi`
is refused at startup until PR 6. Multi-tenant code runs only in tests before then.

Amended 2026-11-22 (D2, D13). The build order is 1 to 4b, then R1 to R4, then K (per-org keys, amended 2026-11-22), then 5 and 6. Every
R step is required before 6 can enable multi mode; none is optional. The R steps keep their
own labels, so the existing references to steps 5 and 6 still hold. SQLite stays unchanged
byte for byte through every R step: a test compares its schema (`sqlite_master.sql`) with
the release before. No R step starts before the owner approves this amendment.

1. **This spec.** Docs only.
2. **Mode, org registry and columns.**
   - Adds `KYDRIVE_TENANCY`, recorded at first start, and `drive_orgs` with the default org.
   - One appended drive schema entry: `org_id` on every **O** table, with the default for
     existing rows, and every trigger above.
   - The table classification lists.
   - Tests: an upgrade test from a database made by the previous release, in which every
     existing store test passes and the same queries return the same rows.
     `TestEveryTableIsClassified` and `TestOrgOwnedTablesHaveOrgID`. A trigger test per
     same-org rule. The full `go test -race ./...`.
3. **Scoping**, in two PRs.
   - 3a, the store: the org predicate in `rankSQL` and `itemRankSQL`, `activePrincipal` on
     every credential path, `org_id` on every insert, and the org filter on every member
     lookup in the Isolation table. Organisation links scoped (D6). A test-only
     constructor builds several orgs. Tests: `TestOrgSQLNamesOrgID` and store-level
     cross-org tests, including one with the triggers dropped.
   - 3b, administration: the admin route classes and `X-Ky-Org`, the staff-org rule for
     `role='admin'` (D9), the refused routes, and the admin directory, audit, leavers and
     handover bound to the selected org. Test: `TestCrossOrgMatrix` over every route.
     As built: the matrix covers every `/api/drive` route with an ID in its path, as an
     org A session and as staff acting in org A. It does not call `/dav`, `/mcp` or the
     other credential types; those reach the same rank and `activePrincipal` checks that
     the 3a store tests cover, which is an argument, not a test. `KYDRIVE_STAFF_ORG` is not read yet: configuration still
     refuses multi-tenant mode, so the staff org reaches the store only from tests until
     step 6.
   - Single-tenant runs the whole existing suite unchanged after each.
4. **Identity binding** (needs KyIdentity step 3).
   - `org_id` from the ID token, the step-up token and the logout token.
   - `org_id` in the `syncauth` webhook receiver, which #154 already moved to `syncauth`
     and SCIM bodies.
   - The `/api/suite/orgs` poller, through a `ky-primitives/suitedir` `Orgs` method (T
     PR 3).
   - Suite groups per org. Inbound SCIM off in multi-tenant mode. Forced auto-provisioning.
   - KyPost `org_id`, which lands with a matching KyPost PR. `docs/KYPOST.md` changes in
     both.
   - Tests: every point of the downstream contract, at every entry point, with the claim
     absent and mismatched. Single-tenant golden callback and webhook behaviour is
     unchanged.
   - As built, in two PRs. 4a: the tokens, the webhook, the org poller, forced
     provisioning, the unique subject index and the installer refusal. 4b: suite groups per
     org, which needs a ky-primitives `suitedir.Groups` that takes an org (until then a
     multi-tenant install does not read suite groups), and KyPost `org_id`. 4a and its merged follow-ups have these as-built details:
     - Amended by #180: a back-channel logout by `sid` ends only that login's sessions
       in the token's org, leaving and alerting on same-SID sessions in other orgs. Each
       `jti` is spent in the revocation transaction, so a replay has no effect and a failed
       revocation can be retried. A subject-wide logout checks the org, logs a mismatch as
       an alert and still applies, as above.
     - The unique subject index is created with `IF NOT EXISTS` each time a multi-tenant
       store opens (`recordTenancy`), not by a versioned `initMultiTenant`. A single-tenant
       store never runs it.
     - A webhook from another org answers 400, so KyIdentity does not retry it. A webhook for
       an org not yet registered answers 500, so it is retried until the poll lists the org.
       `user.mfa_reset` applies whatever the org.
     - The poll mirrors status, `enabled` and `storage_bytes` (since 2026-11-23 the pool, D7), which `activePrincipal`
       already enforces. The status transaction's audit row (`tenancy.org_status`) and
       editor revocation are step 5's.
   - 4b as built: KyPost sends `org_id` (KyPost-Server `docs/KYDRIVE.md`); the elected
     suite-group worker uses `suitedir.GroupChanges` (drive schema 44, see Suite groups).
- **R1. PostgreSQL drive store.**
  - `drive.Open` on both drivers (today SQLite only, `internal/store/sqlstore.go:54-60`).
    The drive store's 312 statements use `?` and need the main store's rebind. Its SQLite-only
    SQL needs porting: `julianday` and `strftime` (3 each), one `INSERT OR`, one `PRAGMA`,
    and the trigger DDL, whose 18 value comparisons with `IS NOT` (`tenancy.go`) become
    `IS DISTINCT FROM`.
  - `fits` locks the row its quota check reads (Quotas), since PostgreSQL does not serialise
    writers. A test runs two concurrent uploads with room for one on PostgreSQL, against
    the per-workspace quota.
  - A PostgreSQL drive schema with every table. `org_id` on every **O** table is a foreign key
    to `drive_orgs(id)`. Schema 27's and 28's triggers and `recordTenancy`'s unique subject
    index exist under the same names.
  - The catalogue tests read both backends (Tests). Every drive, tenancy and cross-org test,
    `TestCrossOrgMatrix` included, runs on both, against PostgreSQL in CI.
  - `migrate-postgres` for a single-tenant SQLite install, by the replica pattern: one ordered
    table list (`migrationTables`), in foreign-key order, for migration and the backup
    snapshot; sequences advanced; a restore drill that inserts into every table afterwards.
  - Multi mode stays refused.
  - R1 ships in two PRs: R1a, the drive store on PostgreSQL, then R1b, `migrate-postgres`.
  - R1a as built:
    - `internal/qmark` opens PostgreSQL through pgx, renumbering `?` and `?NNN` and binding a
      Go bool to an integer parameter as 1 or 0. The 312 statements are unchanged.
    - The PostgreSQL schema is created whole at version 28 (`schema_postgres.go`). The
      triggers come from the same generator as SQLite's. A few SQLite functions
      (`julianday`, `unixepoch()`, two-argument `max` and `min`, `printf('%020d')`) are
      PostgreSQL functions there.
    - Departure from the Quotas section: `fits` takes no row lock. Every PostgreSQL transaction
      and statement is serializable (`default_transaction_isolation`, set by `qmark.Open`),
      the main store's included. Every drive and main-store transaction reruns on a
      serialization failure (`qmark.Retry`). This covers the quota check, a credential created
      while a password change or logout commits, and every other read-then-write the one
      SQLite writer protected. A statement outside a transaction run through `Exec` reruns too
      (`qmark`'s connection does it, amended 2026-11-23); a query read through `Query` does not.
    - A PostgreSQL start holds a database-wide advisory lock while it migrates and opens the
      store, so processes starting together create the schema once. Step 6 still owns the
      bootstrap administrator and its password file, which are written after the store opens.
    - A name retry inside a transaction runs in a savepoint. Change rows take their seq under a
      per-workspace transaction lock, so a cursor never passes a row that commits later.
    - Not ported until their own steps: content search (R2) and backups (R3) stay SQLite only,
      and their tests skip on PostgreSQL.
  - R1b as built:
    - `migrate-postgres` runs with the SQLite install's settings and reads the target only
      from `KY_MIGRATE_POSTGRES_DSN`. It snapshots the database, upgrades the snapshot,
      creates the schema by opening a store on the target, and copies every table in
      `migrationTables` order in one transaction, comparing row counts and summed row hashes
      before it commits. `-check` rolls the copy back.
    - The rows a store open writes on an empty database (`drive_orgs`, `drive_key`,
      `server_settings`) are replaced by the source's. Change rows keep their seq, and every
      identity and serial sequence is set past the copied rows.
    - The restore drill is `TestMigrateToPostgresKeepsEveryRow`: a source with a row in
      every table, then a new audit row and change row on the copy. Only `audit_records` and
      `drive_changes` take database-made IDs; every other table's keys come from the code.
      The backup snapshot's use of `migrationTables` is R3's.
    - A SQLite server now holds a lock on its database file while it runs (`LockSQLite`), as
      the replica pattern's does, so a migration never copies a database being written.

- **R2. Shared file storage and search** (object storage decided 2026-11-23, question 13).
  - **One storage interface, two backends.** Blobs, staging segments, viewing copies,
    thumbnails, text caches and the per-org search index (below) go through one interface:
    put an object whole under a new name, read it (with byte ranges), delete it, and list a
    prefix.
    - **Directory backend:** today's files. A single-tenant install uses it under `<data>`,
      unchanged byte for byte.
    - **S3-compatible backend:** the hosted install's only backend (owner decision
      2026-11-23: no disk-volume fallback). Multi mode refuses to start without it (D13,
      step 6). Built in #175.
  - **What each backend must provide:**
    - write-once objects named by random UUID;
    - an atomic publish (a rename, or a conditional put, `If-None-Match: *`);
    - read-after-write across hosts (unverified for each provider);
    - a listing for the orphan sweeps;
    - deletion only after a committed transaction or by the elected worker.
  - **Uploads on S3.** Each staging segment is its own object. Completion already streams the
    segments into one newly sealed blob (`CompleteUpload`, `uploads.go:217`), so no
    server-side compose is needed.
  - **Reads on S3.** Downloads, previews and the editor seek within a sealed blob
    (`openSealed`, `sealed.go:176`), which byte-range reads serve. Unverified: their latency
    for previews.
  - **Credentials.** The endpoint, bucket and region come from the environment. The access
    key's secret comes from the environment or a file named by it (a `_FILE` variable, as for
    the deployment key). No credential is ever logged or put in an error message. The
    replica configuration fingerprint (R3) covers the endpoint and bucket, not the secret.
  - **Search index in object storage.** With per-org search keys (D14), each org's index is
    one SQLite file in today's format.
    - The elected indexer (R3) writes a batch into a new copy, seals it under the org key,
      and puts it as a new object. Then it moves the org's row in `drive_search_index(org_id,
      object, version)` to it with a compare-and-set, and deletes the old object.
    - A replica answering a search fetches the org's current object into a bounded local
      cache. The object is immutable, so the cached copy is exact.
    - The indexing queue (`queue`) and `pending` counts live in PostgreSQL, the same on every
      replica.
    - A purge deletes the org's row and objects by org ID (Lifecycle, `deleted` step 4).
    - Unverified: the cost of rewriting a large org's index per batch, and the fetch time of
      a cold cache. Segmenting the index is the later fix.
  - **Backups of objects** are the provider's copy, which the owner's price includes. Old
    object versions it keeps are unreadable once an org's key is destroyed (D14). How a
    KyDrive capsule names its bucket is R3's (unverified).
  - A new S3 client is the one new dependency, and the build PR gives its reason.
  - Tests: one contract suite runs against each backend, the S3 one against a local
    S3-compatible server in CI. Two processes write, read and sweep the same store. Every log
    line and error from the S3 backend is scanned for the secret.
  - As built in Track 3: `KYDRIVE_S3_*` opens the existing bucket backend at runtime;
    `KY_CELLS` is validated and activated after the replica configuration check, before serving;
    opening a mismatched replica cannot change shared serving state. Schema 31 retains immutable homes,
    serves only configured cells (staff excepted), and upgrades PostgreSQL v30 atomically.
    `ObjectPrefix` supplies cell/org prefixes to blob, staging, view and cache paths.
    Desktop token/account responses carry exact directory issuer/sub and the stored org.
  - R2b is implemented in hosted test mode: 32 MiB per-org in-memory SQLite snapshots,
    AES-256-GCM sealed under an org subkey with org/object/version AAD, immutable S3 objects,
    a shared queue with generation-aware acknowledgements, and pointer CAS in PostgreSQL.
    Replicas cache up to 64 MiB of ciphertext and deserialize private RAM copies. Purge
    removes the aggregate rows and every nested org object; tombstone cleanup retries.
    The elected worker reconciles org files and rewrites snapshots per batch; provider and
    large-org costs remain unmeasured. The normal single-tenant index files are unchanged.
  - Remaining qualification: provider consistency/durability, production-size indexing,
    object-store restore, full suite/desktop and hosted Office acceptance. These changes do
    not lift PR #203's release gate or establish hosted readiness.
- **R3. Replica plumbing**, porting the replica pattern's "Product rollout contract" (a) to (e).
  - `/livez`, and `/readyz` (a database ping, cached for one second, 503 while draining), with
    its drain order on SIGTERM. As built: `/readyz` turns 503 at SIGTERM, then every route
    keeps serving for `api.ReadyDrain` (5 s) before today's shutdown; the backup wait is
    unchanged, so `stop_grace_period` covers 5 s + 5 s + 17 min (`TestComposeGracePeriod...`).
    Compose and Kubernetes probe `/readyz` (Kubernetes every second) and `/livez`. Today there is `/healthz` (`drive_handlers.go:93`) and a 5 s
    shutdown (`main.go:157`).
  - The shared-configuration fingerprint (`replica_config_fingerprint`, `accept-replica-config`)
    over the base's fields plus KyDrive's own: KySignOn, KyPost, Euro-Office, the storage
    root, the tenancy mode and the staff org. As built: presently loaded shared settings,
    validated Euro-Office defaults and key material are fingerprinted with field-separated
    HMAC-SHA256 under the retained deployment key (`internal/config/replica.go`,
    `internal/editor/replica.go`). `UpdateReplicaConfig` serializes independent first starts
    and explicit acceptance with a row lock; acceptance and names-only audit commit together.
    Corrupt records and deployment/device key, tenancy or staff identity changes fail closed.
    New fields merge without dropping unknown fields. Bulk settings hide the record and
    restore reset removes it. Single-mode startup is a no-op; the multi loader gate stays
    closed. S3 endpoint, bucket, signing region, addressing mode and sorted `KY_CELLS`
    now join the fingerprint; access credentials remain excluded. See Deployment's shared
    configuration workflow and real-PG concurrency/rollback tests.
  - Keys from outside the data directory (D13). As built: the configuration boundary
    (`internal/config/replica_keys.go`, `config.go`) validates tenancy before creating keys.
    Multi mode requires an explicit `KY_ENCRYPTION_KEY` and reads an existing private
    `KYDRIVE_IDENTITY_KEY_FILE` outside `KY_DATA_DIR`, checking resolved ancestry even for
    a fresh data directory. It refuses local `encryption.key`/`identity.key` copies and
    never mints either key. Server/operator refusal tests compare the whole key/data tree
    before and after missing, malformed, public or misplaced key input. Valid external
    keys still reach the closed multi-mode startup gate. Single mode keeps today's
    create-once/load-retained behavior; other R3 mechanisms remain unbuilt.
  - One elected worker (`scheduled-worker`, a session advisory lock) runs every job
    `cmd/server` starts today (`main.go:244-258`): editor revocations, retention and the purge,
    suite groups, the org poll, blob sealing, expiry cleanup, the search indexer and the backup
    schedule. Each replica still resolves the KyPost pairing for itself (`StartKyPost`,
    `main.go:242`), since every replica needs the secret. As built: `ApplyOrgs` advances
    `orgs_since` only when greater, in the org page's transaction, with int64 SQL casts on
    both backends. Independent database handles test stale/repeated/concurrent pages,
    large cursors and page rollback. As built: `store.WithReplicaLock` supplies the
    multi-PG session-lock boundary (`internal/store/replica_lock.go`), schema/name scoped,
    with no callback on contention, context cancellation after session loss and physical
    connection discard on every exit. Real-PG tests use independent pools, callback
    errors/panic, cancellation while work finishes and actual backend termination/takeover.
    It requires direct connections or session pooling; callbacks use the ordinary pool
    and honor cancellation. As built: `startJobs` (`cmd/server/worker.go`) runs every job
    above only on the `scheduled-worker` holder, all on its lock's context; standbys retry
    every 10 s, and a new holder waits 3 s, past a lost holder's session probe, before
    starting. Single mode starts each job directly, as before. `TestOneReplicaRunsTheJobs`
    (two pools, one database) checks one worker, no overlap, and takeover after the
    holder's backend is terminated. This is neither exactly-once execution nor an
    external-effect fence; every job is idempotent.
  - The `backup-run` lease for scheduled, manual and CLI runs. As built: `backup.OneRun`
    wraps the scheduled run (with its bulk prune and check), the admin route and CLI
    `deposit`; a contender gets `recoveryclient.ErrInProgress` (409 on the route) without
    collecting. Session loss cancels collection; sealing and upload already under way
    finish.
  - The PostgreSQL snapshot backup. As built: in multi mode `backup.Collect` calls
    `store.SnapshotPostgres`, which reads every table in one REPEATABLE READ READ ONLY
    transaction, on a connection of its own, into a private SQLite file in the recorded
    tenancy, checks each table's count and row digests, then SQLite's integrity and
    foreign-key checks, and seals it as `data/ky_server.db`. The copy drops the SQLite
    triggers and recreates them after: a deleted org's unpurged rows passed them when written.
    `migrate-postgres` restores it into an empty database in the tenancy the file records,
    with the PostgreSQL triggers disabled for the copy in multi mode, and `restore-reset`
    opens it in that tenancy. `TestPostgresSnapshotRestoresEveryRow` compares every table
    row for row after the round trip, with writes during the snapshot excluded. Single-tenant
    PostgreSQL still refuses a deposit. `ResetAfterRestore` is KyDrive's
    `prepareRestoredDatabase`: it drops the session-like tables and the fingerprint. The
    Restic bulk from shared storage remains unbuilt.
- **R4. State in the database**: every row of the in-memory table above (WebDAV locks,
  Euro-Office thumbnail tickets, sign-in and per-IP attempt windows, device-signature nonces,
  spent CAPTCHA challenges, the KyPost replay cache), on PostgreSQL only. SQLite keeps the
  in-memory versions. The expiry sweeps run on the elected worker.
  As built (`internal/store/shared.go` and `davlocks.go`, store migrations 14 and 15,
  PostgreSQL only): `store.Shared` holds `shared_windows` (every `allowAttempt` key: sign-in,
  per-IP and office budgets, one upsert per key with database time; per-address keys are
  replica-keyed rotating hashes since store migration 23, so those windows bind per replica), `shared_spent` (unique
  on kind and ID: PoW salts, KyPost event IDs with `Forget` kept, and `device:<id>` nonces)
  `shared_tickets`, and `shared_dav_locks`: x/net's memLS rules on one table, tokens signed
  under a key derived from the deployment key, a lock without a timeout (the one x/net takes
  around a write without `If`) and a request's hold bounded at one hour, so a replica that
  dies mid-request blocks the item no longer than a crashed client's LOCK. Lock rows hold no
  names (migration 16): each path part is a keyed hash over the path up to it, and the root and
  owner a refresh echoes are sealed under a key derived from the deployment key. One request
  makes at most 8 calls on the table, and the server caps headers at 64 KB. The tickets keep the in-memory semantics: a ticket stays valid
  until its conversion returns or two minutes pass, not single use, because the fetch also needs the
  Document Server's signed token. A ticket stores no file name. A shared-state failure refuses.
  The tables are in neither the snapshot nor `migrate-postgres`: a restore starts with fresh
  windows. `TestReplicasShare*` send each hit or replay to a second replica. Not
  covered by the table above, and still per process: the office-network list
  (`s.exempt`, reloaded only by the replica that saved it) and the `exempted` counter.
- **PostgreSQL follow-ups for steps already built.** Each was built and tested on SQLite
  only, and R1 or R3 picks it up:

  | Step | Needs |
  |---|---|
  | 3a (#158) | Schema 27's columns and triggers on PostgreSQL, with the foreign keys (R1). `rankSQL`, `itemRankSQL`, `activePrincipal`, `sameOrg`, `userOrg` and `workspaceOrg` use only `EXISTS`, joins, `CASE` and `COALESCE`, so they should port as they are once rebound; R1's tests on both backends prove it. The cross-org store tests, the one with triggers dropped included, run on both (R1). `TestOrgSQLNamesOrgID` is a source scan and needs nothing. The upgrade test stays SQLite only, since a PostgreSQL multi-tenant database is always new. |
  | 3b (#159) | Schema 28's staff triggers on PostgreSQL (R1). `TestCrossOrgMatrix` on both (R1). |
  | 4a (#160) | `recordTenancy`'s partial unique index on PostgreSQL, and `ApplyOrgs` and `OrgsSince` there (R1). The org poll under the elected worker in place of `orgsMu`, with a monotonic `orgs_since` (R3). The sign-in attempt limits it relies on move to R4. |
  | 4b | The suite-group reconcile under the elected worker (R3), and its tests on both backends (R1). |

- **K. Per-org data keys** (D14, multi-tenant only). It merges after R4 and before 5, in the
  build order above. It depends only on R2 (where blobs live), so work on it may start once R2
  merges.
  - `drive_org_keys`, the wrap under the deployment key, and the `kydrive-org` stanza for
    blobs, view copies, staging, thumbnails and text. Name and search keys per org, and the
    replica key cache.
  - The org-wide purge is step 5's, so K adds no purge. Step 5 builds its key step (Lifecycle,
    `deleted` step 5) and the multi-mode restore reset with it. K's own deliverable is the
    sealing, so K ships and is tested on its own.
  - Tests:
    - A blob, cache file and name sealed for org A fail to open under org B's key, or with
      the stanza's org ID changed.
    - A wrapped key copied onto another org's row fails to open.
    - Multi mode refuses a `kydrive` stanza, and single-tenant mode refuses a `kydrive-org`
      one.
    - Single-tenant sealing is byte-compatible with the release before (the upgrade tests),
      and an upgraded single-tenant install has no `drive_org_keys` row.
    - The same name in two orgs gets two `name_hmac` values.
    - Deleting an org's `drive_org_keys` row makes its blobs, caches and names unopenable,
      on every replica once the cache is evicted.
  - As built (`internal/drive/orgkeys.go`, `orgkeys_test.go`):
    - `drive_org_keys` is created by every multi-tenant open, not by a schema entry, so SQLite
      and single-tenant PostgreSQL schemas are unchanged. A multi-tenant snapshot and
      `migrate-postgres` copy it after `drive_orgs` (`multiTables`), so a capsule restore
      brings every key back.
    - A multi-tenant database or capsule made before K is refused at open, before anything is
      written (`ErrBeforeOrgKeys`): its names and blobs are under the deployment key, and no
      release ever started multi-tenant, so there is no upgrade, only a new install.
    - A key is created in the staff seed's transaction and in each poll page's, never for a
      deleted org, and never replaces one.
    - The cache holds active orgs' keys for one minute. `ApplyOrgs` evicts its page's orgs and
      the purge its org on the replica that runs them; other replicas drop them within the
      minute, while `activePrincipal` already refuses the org.
    - The purge deletes the key in the transaction that sets `purged=1` (Lifecycle, `deleted`
      step 5). After a restore, the next poll that reports the org deleted purges it again,
      key included. The restore reset's suspension of every org is still step 5's; until a
      poll succeeds, the restored mirror is not fresh and serves no customer org.
    - Callers take a `drive.Keys`: `KeysFor(workspace)`, `UserKeys(user)`, or
      `Deployment(key)` in single-tenant-only code (format upgrade, legacy sealing, Restic
      bulk, content search). Uploads, KyPost tickets and viewing copies choose theirs in the
      store. An org stanza makes the header `5+len(org)` bytes longer.
    - Search keys are per org in hosted S3 mode: `OrgKeys` derives the hosted search
      root from the org data key; the per-org index uses its own token/ref/vocabulary keys.
    - No rewrap is built. The deployment key cannot change on an install (D13, R3), so `kek` 1
      is the only KEK, and any other value refuses.
5. **Quotas and lifecycle.**
   - The suite-wide org pool in `fits`, failing closed, and the usage reports to KyIdentity
     (D7, Quotas). It needs KyIdentity's pool contract. It is required for launch, so step 6
     cannot enable multi mode without it.
   - Status enforcement, the retention pause, the editor revocation at suspension, the
     purge job, and the erase rule (shared items to the successor, the rest deleted; Lifecycle,
     "A member erases their account, or leaves").
   - The capacity measurement (question 6), before PR 6 can enable the mode.
   - Amended 2026-11-22: built after R1 to R4, on both backends. The org pool check relies on serializable
     transactions, not a row lock (Quotas, Concurrency). The purge and the leaver job run on the elected worker.
   - Amended again 2026-11-22: built after K. The purge's step 4 deletes the index by org ID
     and its step 5 destroys the org key (D14). The multi-mode restore reset suspends every
     org until a full poll. Its tests:
     - after a purge, a blob left on the storage on purpose cannot be opened;
     - the org's index rows and vocabulary are gone, with the key already destroyed;
     - a restore serves no org before the first full poll, and purges again an org the poll
       reports `deleted`.
   - Tests: the quota on every path in the Quotas table, plus the source scan. Two parallel
     uploads with room for one. `TestSuspendedOrgServesNothing` for every credential type.
     Resume restores long-lived credentials. The purge leaves no row, blob, thumbnail, text
     entry, staging directory or index ref for the org, which is checked against the
     classification. The purge is killed halfway and rerun.
   - Erase tests (`user.erased` and `/api/suite/erased`):
     - Each shared item goes to the longest-standing member with manager rights on it, else
       editor, else any access, with every person and group share and organisation link
       still working for the same people, including access inherited from a shared parent
       folder, and its guest links revoked.
     - A file shared only by guest link, or named by no other active member's record, is
       deleted with the rest; files the member put in a shared workspace stay.
     - An owner deactivated before the erase arrives gives the same successors and keeps the
       same items as one erased while active.
     - An erase replayed from `/api/suite/erased` after a restore deletes again.
     - An org due for deletion meanwhile erases nothing until it is active again; a suspended one goes on.
     - `user.deleted` alone, a member who drops out of a group list, and a poll that fails or
       is truncated, move and delete nothing. An org that goes straight from `active` to `deleted` has its editor sessions revoked before any row is deleted. A write into a deleted org is refused by the trigger.
6. **Enable multi-tenant mode.** Startup accepts `multi` on an empty database with
   `KYDRIVE_STAFF_ORG`, and seeds that org's row before bootstrap (Local accounts). It also
   requires a replica-capable install (D13): the PostgreSQL driver, S3-compatible object
   storage configured (`KYDRIVE_S3_*`, with the secret from the environment or a file) and
   reachable, both keys outside the data directory, and the R3 and R4 mechanisms in place. Otherwise it refuses to start and names each missing piece.
   - First start is serialised. Replicas usually start together on the empty database, so
     the steps that record `tenancy_mode` and `staff_org`, seed the staff org's row and create
     the bootstrap administrator run in one transaction under a database-wide advisory lock.
     The replica pattern already serialises migrations and initial admin creation this way.
     A replica that gets the lock second finds the records and the account, checks that its
     own mode and staff org match them (refusing to start if they differ), and writes no
     password file. The replica that created the account logs that it wrote
     `initial-admin-password`, so the operator knows which data directory holds it. The admin UI gains the org selector and staff audit views. Operator
   docs: `INSTALL.md`, `docs/DEPLOYMENT.md`, `docs/PERMISSIONS.md`, and
   `docs/ASSURANCE-CASE.md`, whose trust boundaries change here.
   - Tests: a **two-replica test**: two server processes, one PostgreSQL database and the
     shared storage. It signs in on one replica and uses the session on the other, uploads on
     one and downloads on the other, and checks that a WebDAV lock taken on one refuses a
     write on the other. A KyPost event, a device signature and a CAPTCHA spent on one
     replica are each refused on the other, and a sign-in window filled on one holds on the
     other. When the elected worker is killed, the other takes its jobs within a minute. A
     replica with another shared setting refuses to start, and SIGTERM drains one replica
     while the other keeps serving. Also a start refused for each missing piece of D13. The two
     replicas also start at once on an empty database, and the test expects one mode record, one
     staff org row, one bootstrap administrator and one password file.
   - The browser flow for staff org selection (`UI-VERIFICATION.md`). An end-to-end
     run against a KyIdentity in multi-tenant mode (unverified: whether one can run in CI
     before KyIdentity PR 6).

## Hosted Office qualification — owner Priority 2 (2026-11-23)

This is approved suite planning direction, not a competitor-parity suggestion or a claim
of readiness. Complete the critical shared S3 client, R3/R4/K, isolation/lifecycle/pool,
reliability/security and startup/launch acceptance gates first. Then qualify and package
**the existing Euro-Office integration** for hosted documents, spreadsheets and presentations;
no new editor is commissioned. Preserve the existing shared-editor architecture and supported
placement rules. This plan change does not authorize deployments or reset in-flight verification.

### Inventory: implemented is not hosted-qualified

| Capability/evidence | Current status | Qualification still required |
|---|---|---|
| Create/open/edit DOCX, XLSX, PPTX | Implemented. `docs/ACCEPTANCE.md:10,13,29` records two-user DOCX collaboration, save/reopen and XLSX/PPTX round trips. | Fresh hosted, multi-org evidence for all three formats on the accepted release; historical local fixtures do not establish it. |
| Permission loss and offboarding | Local second-user deactivation/drop queue and retained shared documents are recorded at `docs/ACCEPTANCE.md:29,33`. | Real KyIdentity member/group lifecycle, active editor revocation and in-flight save behavior across replicas; preserve workspace-owned content and wrong-org refusals. `docs/PILOT.md:55-57` leaves live collaboration/offboarding open. |
| Deployment/restart/recovery | Existing supported packaging is documented in `docs/EURO-DOCKER.md`; its local fixture checks JWT refusal, health and persisted editor volumes (`:63-71`). Pilot records live editing and separate recovery drills. | Rehearse interruption, editor/Drive replica restart, upgrade/rollback and independent restore on the hosted topology, with HTTPS both ways and no change to current deployment authorization. Record exact artifacts/capture conditions. |
| Provenance | `docs/PILOT.md:15` and `docs/EURO-PROVENANCE.md` record source/build correspondence for the pinned editor artifact; they claim no independent reproducible rebuild. | Assess the candidate hosted release's source, build/release chain, digest and provenance against existing release gates; retain the distinction between correspondence and an independent rebuild. Owner acceptance remains required. |

### Qualification sequence after critical gates

1. Reconcile the inventory above against the accepted current code/artifacts and existing
   evidence. Preserve the original fixture conditions and mark unverified/live gaps explicitly.
2. Exercise simultaneous collaboration, permission loss/offboarding, wrong-org editor/session
   IDs and interrupted/conflicting saves for documents, sheets and presentations. A successful
   ordinary save alone does not qualify live collaboration or offboarding.
3. Exercise supported hosted packaging, pinned-image provenance, restart/rollback and complete
   restore; record results in the existing acceptance/provenance/pilot records. Local evidence
   and historical live evidence remain separate from current hosted acceptance.
4. Package and describe only the qualified capability. Euro-Office and the server process
   **plaintext** for ordinary editing; Drive vault E2EE does not transfer. Keep vault restrictions
   and confidentiality contracts intact.

Distinct product/release decisions still to surface are acceptance of the candidate provenance
and hosted qualification evidence, and any advertised collaboration capacity, availability or
support promises. Do not select limits or promises from competitor listings. The editor choice,
shared-editor design and current placement restrictions are already decided, not reopened here.

The suite owner's durable direction is in workspace `AGENTS.md`, User Preferences. The
first-party-source research at `zentrimail-site/docs/research/competitor-product-gaps-2026-11-23.md`
is evidence, not shipped status or roadmap authority; its password-manager recommendation is
superseded. There is **no first-party password-manager product/builder/task**: compatibility
with existing managers is sufficient and new integration is optional. VPN/AI remain optional
with no new work. Android photo backup stays with the existing KyDrive-for-Android builder;
this server plan creates no duplicate mobile owner or implementation.

## Residual risks (accepted)

- **One database, one Euro-Office and one elected worker for every org.** Replicas spread
  requests, not database writes, editor sessions or indexing, so a busy org can still slow the
  others. Capacity is unmeasured (question 6).
- **Application replicas are not database high availability.** Every replica uses one
  PostgreSQL database. When it is down, every replica is unready. Its replication and failover
  are the operator's (the replica pattern).
- **A capsule restore rolls back every org.** There is no per-org restore.
- **Export ends at deletion.** A member who did not download their files
  before then cannot get them. Billing must give the deletion date and explain the
  personal export window before scheduling (Export).
- **Backups outlive deletion.** A deleted org's blobs and rows stay in capsules and Restic
  snapshots until backup retention drops them. So does its wrapped key: anyone with a capsule
  and the custodian shares can still read the org. Per-org keys make everything outside the
  backups unreadable (D14), not the backups. Restic bulk pruning is opt-in and off by
  default (root `AGENTS.md`).
- **Stale status.** If `/api/suite/orgs` cannot be read, KyDrive keeps the last status it
  saw, and alerts the operator after 10 minutes. A suspension is then late until the next
  successful poll, by at most 24 hours (question 4). A signed logout that names the suspension
  ends that at once: its org is held (503) until the list is read again. Its content is safe meanwhile: purges and
  retention stop after an hour without a poll.
- **Shared pair secret.** A stolen KyPost pair secret reaches every org's users whose
  subjects it can name, though only the three peer actions.
- **Staff see directories and workspace names**, never file names or content.
- **The search index** (a file on SQLite, an object per org on the hosted install) shows word-frequency and
  co-occurrence patterns to whoever reads it, as it does across users today (root
  `AGENTS.md`). In multi mode its term hashes are keyed per org (D14), so the patterns stay
  within each org and cannot be linked across orgs.
- **Euro-Office and the server read plaintext**, as today, outside end-to-end vaults (D15).
- **Room another app holds is unavailable for up to a grant's life.** A grant reserves its bytes until its app reports again (Quotas).

## Questions, settled by the owner on 2026-11-20

1. **Export while deletion is scheduled.** Implemented against T's `export_only` amendment
   (Export). Only members KyIdentity admits receive the restricted session; there is no staff export.
2. **How KyDrive knows the staff org.** `KYDRIVE_STAFF_ORG`, recorded at first start and
   immutable like the mode.
3. **Linked computers when an org is deleted.** Revoked without a wipe: the customer keeps
   their own copy.
4. **`/api/suite/orgs` unreachable.** Keep the last status, and alert the operator after 10
   minutes. Refusing credentials in every org would turn a KyIdentity outage into a KyDrive
   outage for every customer. Amended 2026-11-23: the last status is kept for at most
   `drive.OrgsMaxAge` after the last successful poll (`server_settings.orgs_fresh_until`).
   Past it, every org except the staff org is served nothing until a poll succeeds, so a long
   outage cannot keep a suspended or deleted org working. Amended 2026-12-22 by the owner: the
   limit is 24 hours, was 1 hour, and past it requests answer 503 and keep the session, device
   and tokens. A suspension KyIdentity makes during an outage can therefore be up to 24 hours
   late; a refusal KyDrive has already read counts at once. Deleting for good stops after an
   hour (Lifecycle, "As built"). The limits hold once every replica runs this version. Uploads
   go on as long, up to the last storage ceiling (Quotas, "Failing closed"); nobody can sign in
   anew. A restore starts stale, which also
   serves the restore rule (Lifecycle, `deleted`). A `deleted` org stays deleted: the mirror's
   upsert never changes a deleted row.
5. **Deleted orgs in backups.** Accepted. The hosted install must run bulk retention so
   copies age out. Amended 2026-11-22: per-org keys destroyed at purge (D14, step K) make
   every copy outside the backups unreadable. The backups themselves keep the wrapped key until
   their retention ends, because the KEK is the deployment key, which every capsule carries.
6. **Capacity.** Measure a target (orgs, stored bytes, writes a minute, concurrent editor
   sessions) before launch. Amended 2026-11-22: measure on the replica deployment of step 6.
   D2 is no longer the fallback.
7. **Staging bytes outside the quota.** Accepted, given the bounds in Quotas.
8. **What an organisation link is called on the hosted service.** "Household link" (2026-11-20). Reopened by the 2026-11-23 plans: question 16.
9. **Webhook compatibility.** Checked: the two sides do not interoperate (Signed webhook).
   Fixed ahead of PR 4 by #154, in both modes.
10. **Suite group poll cost.** The bulk feed replaces per-org polling. Repeat the
    production load test from question 6 to qualify request load and membership removal lag.
11. **Per-workspace retention on the hosted service.** Stays refused (D10). Revisit only if
    customers ask, Business teams included. Owner decision 2026-11-23: no automatic version
    pruning at launch. Versions are pruned only through a workspace's `keep_versions`
    (`retention.go:59`), which defaults to 0 (keep every version) and which D10 refuses to
    set in multi mode, so every version is kept until its file is purged.
12. **A member's My files after they leave** (every plan). Amended 2026-11-23: shared items
    pass to the longest-standing member with manager, then editor, then any access, and the
    rest is deleted (Lifecycle, "A member erases their account, or leaves"). This replaces
    the earlier rule (shared files to the account holder, the rest to the trash for 90 days),
    and its ask of KyIdentity for the holder's `sub`.

## Questions opened by the 2026-11-22 amendment

13. **Shared file storage (R2). Decided by the owner, 2026-11-23: S3-compatible object
    storage** for blobs, previews and the search index on the hosted install.
    - It costs about $0.014/GB a month with a backup copy, against about $0.07 for volumes.
    - Amended 2026-11-23: there is no disk-volume fallback. A hosted install refuses to start
      without object storage, and single-tenant installs keep their volumes, unchanged.
    - Bucket credentials come from the environment or a file and never appear in a log.
14. **The search index on replicas (R2). Settled by the same decision:** one sealed index
    object per org, in object storage, written by the elected indexer and cached read-only by
    each replica (R2). It replaces the earlier recommendation of PostgreSQL tables. The queue
    and `pending` counts stay in PostgreSQL, so every replica reports the same figure.

## Questions opened by the 2026-11-23 plans

15. **May a member create a shared workspace on the hosted service?** Today D10 allows only
    suite group workspaces there. A Business team, or a family, then gets a shared folder only
    from a KyIdentity group that staff or the billing portal make. Recommendation: let any
    member create one in their own org and manage it. The org's pooled quota (D7) still bounds
    it, and no staff curation is involved. Default until answered: D10 as written.
16. **What an organisation link is called.** Recommendation: by the org's kind from
    `/api/suite/orgs`: "Team link" for Business, "Household link" for Couple and Family, and no
    organisation links on a Personal org of one, where the link would reach only its owner.
    That needs KyIdentity's `business` kind in the poll (D16). The alternative is one neutral
    name for every plan, such as "Members link".
