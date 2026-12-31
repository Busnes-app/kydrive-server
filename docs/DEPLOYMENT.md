# Deployment

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

## NAS package

```sh
cp .env.example .env
cp .env.runtime.example .env.runtime
chmod 600 .env .env.runtime
# Edit origins and credentials; choose persistent paths and an independent bulk mount.
# Create each mount with ownership matching KY_UID:KY_GID (defaults 1000:1000).
docker compose pull
docker compose up -d
docker compose exec app /app/kydrive-server bulk-init
```

For a quick start, Compose runs `ghcr.io/busnes-app/kydrive-server:stable` (`KY_IMAGE` in `.env`), which follows the newest release. Each GitHub release `vX.Y.Z` publishes `:X.Y.Z` once, and so does each daily dependency-update release `vX.Y.Z.N` (`:X.Y.Z.N`); the newest non-prerelease then moves `:stable`. There is no `v` and no `latest`. To hold a version, set `KY_IMAGE` to its `:X.Y.Z[.N]` tag. The release workflow refuses to push a version tag that already exists and master CI writes only commit tags, but the registry itself does not lock tags, so anyone with write access to the package could still move one.

For production, pin the digest: set `KY_IMAGE=ghcr.io/busnes-app/kydrive-server@sha256:<digest>`, taking the digest from the release job's summary (`Published ...@sha256:<digest> as :X.Y.Z`) or from `docker buildx imagetools inspect ghcr.io/busnes-app/kydrive-server:X.Y.Z`. Verify it before first use:

```sh
gh attestation verify oci://ghcr.io/busnes-app/kydrive-server@sha256:<digest> --repo Busnes-app/kydrive-server \
  --cert-identity https://github.com/Busnes-app/kydrive-server/.github/workflows/release-image.yml@refs/tags/v<version>
```

[Verifying releases](VERIFYING-RELEASES.md) also checks that the attestation names the commit the release tag points at, and rebuilds the binary to compare hashes.

To build from source instead, add the build overlay to every command, which tags the build `kydrive-server:local` whatever `KY_IMAGE` says: `docker compose -f docker-compose.yml -f docker-compose.build.yml build`, then `... up -d` with the same two files.

`bulk-init` is safe to rerun: when the repository already opens with this deployment's key it reports that and changes nothing. A repository at that location that the key cannot open is refused (`bulk repository exists but this deployment's key does not open it`); point `KYDRIVE_BULK_BACKUP_REPOSITORY` at the right repository rather than reinitializing.

### Upgrading

- With KyIdentity: update every KyDrive replica before a KyIdentity release that disconnects devices and ends service tokens on "Sign out other sessions". An older KyDrive acknowledges that notice and ends nothing.
- After 0.6.0: local two-factor sign-in (authenticator codes and recovery codes) is removed; two-factor is now provided by KyIdentity sign-in. Local password accounts, such as the recovery administrator, sign in with their password alone, so nobody is locked out by losing a factor. TOTP secrets and recovery codes stored by earlier releases stay in the database, unused; no column or data is dropped.
- 0.4.3: Compose defaults to the published image instead of `kydrive-server:local`. Installs that build from source keep working with the build overlay. An install that ran a separately built `kydrive-server:local` without the overlay, and has no `KY_IMAGE` in `.env`, now pulls the release image: set `KY_IMAGE=kydrive-server:local` to keep the local build.
- 0.4.3: the Compose default moves from `:0.4.2` to `:stable`, so `docker compose pull` takes each new release, daily dependency releases included. An install that wants to stay on a version sets `KY_IMAGE` to it (or pins the digest).
- To move to a new release on `:stable`, check out its tag, then `docker compose pull` and `docker compose up -d`. With a pinned `KY_IMAGE`, set it to the new version or digest first.

The root Compose package serves KyDrive only. It binds HTTP to loopback for the existing HTTPS proxy. Use an explicit Docker-network bind address only when the proxy requires one. SQLite's WAL and durable flushes require a local filesystem with working file locks/fsync, not an SMB-mounted database. A NAS data share is not an independent backup; mount bulk storage from a separate failure domain. Trash and versions count toward quota until purged (see Retention and permanent delete). Restic snapshot pruning (Recovery screen, Document retention) is opt-in, off by default, never forgets the newest KY_BACKUP_KEEP deposit snapshots. KyRecovery-held capsules older than the policy may name forgotten snapshots: set the policy to outlive KyRecovery's retention. An append-only rest-server or Object Lock repository refuses prune by design.

### Moving to PostgreSQL

`migrate-postgres` copies a single-tenant SQLite install into an empty PostgreSQL database, in the tenancy the database records (a restored multi-tenant capsule becomes a multi-tenant database: RESTORE.md). **Not for production yet:** on single-tenant PostgreSQL, KyDrive's own backups do not run until later releases. Move a test install, or one you back up yourself (`pg_dump` plus the data directory).

1. Back up, then stop the server and keep its volumes: `docker compose stop app`. The command refuses while a server holds the SQLite database. Servers from this release on hold a lock on it; stop older ones yourself.
2. Create an empty PostgreSQL database owned by the account KyDrive will use. Put its DSN in a private file, never on a command line: `(umask 077; echo 'KY_MIGRATE_POSTGRES_DSN=postgres://kydrive:<password>@<host>:5432/kydrive?sslmode=verify-full' > migration.env)`. Use `sslmode=verify-full` for a database on another host.
3. Check, then copy. Both run with the SQLite install's own settings and data volume:

   ```sh
   set -a; . ./migration.env; set +a
   docker compose run --rm --no-deps -e KY_MIGRATE_POSTGRES_DSN app /app/kydrive-server migrate-postgres -check
   docker compose run --rm --no-deps -e KY_MIGRATE_POSTGRES_DSN app /app/kydrive-server migrate-postgres
   ```

   The command copies a private snapshot of the database, brought to this release's schema, in one transaction. It then compares every table's row count and content with the snapshot before it commits; `-check` does all of this, then rolls the copied rows back. It leaves KyDrive's schema in the database, with the few rows a first start writes (such as the key check and the tenancy setting); the real run replaces those. Drop the database if you abandon the move. Other work on the same PostgreSQL server, even in another database, can make PostgreSQL interrupt the copy; it then starts again by itself, up to 10 runs in all, keeps nothing of the interrupted run, and logs a line each time. Every run first checks the target again, and stops without deleting anything if a server has written to it. It prints the rows copied per table. It refuses, keeping no rows, a target that holds data or tables KyDrive does not know, a source table it does not know, a different encryption key, and a value PostgreSQL would read differently (a boolean that is not 0 or 1, a malformed time). Times keep microseconds. The snapshot sits in a private `.postgres-migration-*` directory beside the database and is removed when the command ends; after a killed run, remove it by hand.
4. Switch the install over: add a Compose overlay that sets `KY_DB_DRIVER: postgres` and `KY_DB_DSN: ${KY_DB_DSN}` for `app` (the base file pins SQLite), and put `KY_DB_DSN` in `.env`. Keep the same encryption key (`KY_ENCRYPTION_KEY` or `data/encryption.key`) and the data volume: files and the identity key stay there. Delete `migration.env`, then `docker compose up -d`.

The command never writes the SQLite database or your settings. Until PostgreSQL has taken writes, going back is starting the SQLite install again; after that, going back loses those writes.

### Office networks and sign-in limits

KyDrive limits sign-in failures per client address: 20 sign-ins a minute and 10 password changes a minute. Starting single sign-on (the email routing step and the hosted keyring start) has its own budget, `KY_RATE_LIMIT_SSO_START_PER_MINUTE` (default 300 a minute per address, IPv6 grouped by /64, counted per server process), so 200 people behind one address can each start sign-on within a minute; KyIdentity checks and limits the credentials themselves. Staff in one office usually share one public NAT address, so a busy morning can trip those limits for everyone there. List the office's networks, comma-separated (`203.0.113.0/24,2001:db8:1::/48`), in `KY_RATE_LIMIT_EXEMPT_NETWORKS`, or one per line under **Server settings → Office networks**; the two lists are combined. Requests from a listed network skip those per-address limits only, and only up to a shared office budget: all listed networks together get 200 sign-ins and 200 password changes a minute past the per-address windows, after which each office address meets its ordinary per-address window again. These still apply to them: the per-account windows (10 guesses at one account per 15 minutes, 5 password changes per account a minute), the CAPTCHA, step-up, KyIdentity sign-in with its MFA, and every per-address limit on device tokens, desktop linking and guest links.

The list is empty by default. Ranges broader than /16 (IPv4) or /48 (IPv6), loopback, invalid entries and more than 256 networks are refused: by the variable at startup, and with 400 when saved in the UI. A saved list that no longer parses at startup is dropped with a log line; the variable's list stays. The match uses the client address resolved through `KY_TRUSTED_PROXIES`, so a forged `X-Forwarded-For` cannot claim a listed network. Changes are audited as **Office networks changed**, and the screen counts the requests that skipped the limit since the last change or restart.

List only networks you control. Everyone behind a listed address loses the per-address limit, so never list guest Wi-Fi, a shared or public network, a VPN provider's exit, or the reverse proxy's own address (with an incomplete `KY_TRUSTED_PROXIES`, every client appears to come from the proxy, and listing it would exempt the whole internet). A compromised machine on a listed network can still guess at most 10 passwords per account per 15 minutes, but across many accounts.

### How long audit records are kept

Audit records and the activity log are kept for good by default. `KYDRIVE_AUDIT_RETENTION` (a duration
of at least `1h`, such as `8760h` for a year) has the server delete older ones, at start and then
hourly, so a record can stay up to an hour longer. Requests to close an account
(`account.close_required`) stay for a year (365 days) if the period is shorter. The newest activity entry stays,
and so do copyright strikes, the erasure list and the records of access that ended, which are not part
of either log. Deleted records come back only from a backup, and a
backup keeps the records it was made with. With several replicas, one of them does this: set
the same value on all.

## Kubernetes rendering

`deploy/render.py` renders the single-instance Kubernetes drive: persistence, service and TLS ingress. It performs no installation. It needs a digest-pinned drive image and an already provisioned independent bulk PVC.

```sh
python deploy/render.py --drive-url https://kydrive.example.test \
  --drive-image REGISTRY/IMAGE@sha256:DIGEST --bulk-pvc EXISTING_INDEPENDENT_CLAIM \
  --storage-class YOUR_CLASS --output /private/kydrive-rendered
```

Output is protected at 0700/0600; never commit it. Create `drive-integrations` with OIDC/SCIM/bootstrap configuration, supply TLS Secrets through existing ingress/certificate tooling, and read the generated `INSTALL.txt` before applying.

Euro-Office, its Compose overlay and its Kubernetes deployment are removed (whole-drive E2E decision 10). Documents are edited in CryptPad on the client; see [VAULT-INTEGRATION.md](VAULT-INTEGRATION.md).


## Shared replica configuration groundwork

Multi-tenant startup is still refused. This R3 slice implements the shared configuration
check and `accept-replica-config` command for that future mode; it does not enable replicas,
change single-mode behavior, or qualify a hosted service. Actual shared S3 configuration
and its storage-root fingerprint must land before the startup gate opens. There is no
shared disk fallback and no new replica-mode flag.

Before bootstrap, a multi-mode PostgreSQL process compares its effective configuration
(including installer-supplied settings) with the private
`replica_config_fingerprint` row. It records HMAC-SHA256 checks under the retained deployment
key, with a product and field label; raw values never enter the record. Fields cover the
session/cookie, CAPTCHA, provisioning and KyIdentity settings, KyPost pairing, limits, backup schedule/private-recovery policy and tenancy/staff
identity. Device identity and KyPost checks cover key/secret bytes, not host-specific file
paths. `SESSION_TTL` is an internal fixed field, not an environment option.

Data directory, database DSN/pools, bind address, trusted proxies, local backup directories,
timeout tuning and certificate-file paths are host-local. Each replica keeps its own data
directory. Unused inherited generic OIDC/SAML fields do not configure a working integration.
Dynamic KyIdentity peer answers and admin settings already come from shared authorities.
When a future release adds a shared configuration field, its first successful check adds it;
older binaries leave unknown fields intact. This is not a schema downgrade guarantee.

A mismatch reports only field names and refuses startup. For a deliberate mutable change,
stop every replica, install the same configuration on every replica, then run
`/app/kydrive-server accept-replica-config` once with that environment and retained keys
before restarting. It loads existing configuration and records changed field names in
`admin.replica_config_accepted` in the same transaction as the update. It cannot prove the
other stopped hosts were updated; that remains the operator's responsibility. Deployment
key, device identity key, tenancy mode and staff org are immutable here. A corrupt record
also fails closed: restore a valid record rather than accepting over an unknown key check.
The command currently reaches the same closed multi-mode loader gate as startup.

A multi-mode server creates no local account and writes no `initial-admin-password`: its
administrators come from KyIdentity ([Permissions](PERMISSIONS.md#administrators-of-a-multi-tenant-server)),
also on an empty database. Each start disables local accounts that are still there. If KyIdentity
is down, there are no administrator pages; work on the server directly. Multi mode has no inbound SCIM, so `KY_SCIM_ENABLED` defaults to false there
and needs no `KY_SCIM_TOKEN`.

The private row is omitted from all bulk settings responses (including administrators).
Restore reset removes it atomically with restored grants, so a restored database must
establish its configuration again before serving. This does not implement PostgreSQL
backup/restore or remove any other R3/R4/hosted qualification gate.


In multi mode on PostgreSQL, replicas coordinate through two session locks. The replica
holding `scheduled-worker` runs every background job (retention and
purge, the org poll, blob sealing, expired-row cleanup and
the backup schedule); the others retry every 10 seconds, and a new holder waits 3 seconds
before starting so a worker that lost its session has stopped its jobs. Scheduled, manual
and CLI (`deposit`) backups each take `backup-run`; a second one anywhere is refused as
already in progress (409 on the admin route). A lock lives on a reserved session, so use
direct database connections or session pooling, never transaction pooling. Lock sessions
come from a pool of their own, two connections taken out of `KY_DB_MAX_OPEN_CONNS`, so a
replica never opens more than `KY_DB_MAX_OPEN_CONNS` and requests get the rest. Multi mode
refuses to start below 4 (2 for requests, 2 for the locks); budget the database for
`KY_DB_MAX_OPEN_CONNS` per replica. Neither lock is an exactly-once or stale-writer fence: jobs are idempotent, and
a deposit already sealing or uploading when its session dies finishes. Multi-mode startup
and acceptance gates all remain.

### Long transactions

KyDrive's transactions are serializable. While one that writes stays open, PostgreSQL has to remember
every other transaction that ends. It has room for about 10 times `max_connections` of them; once that is
full, it refuses other people's writes until the long one ends, and they get an error to try again
(`503`). With `max_connections` 300 that is about 3,000 transactions, so a transaction of 10 seconds does
harm from about 300 transactions a second on the whole PostgreSQL server, other databases included.

KyDrive keeps its own short: what deletes files asks the database a fixed number of questions, and a deleted
account or organization goes in steps of 1,000 files. One case can take longer: **a single shared
folder with very many files that is handed on because its owner's account was deleted.** It moves in one
transaction, so that nobody sees half of it, at about a second for each 10,000 files.

Watch for `transaction_retries_exhausted` in KyDrive's log and for transactions open for more than 5
seconds (`SELECT pid, now()-xact_start, state FROM pg_stat_activity WHERE xact_start < now() - interval '5 s'`).
A session somebody left open in a console or a backup tool has the same effect. If it happens with work that
belongs there, raise `max_connections`: the room grows with it, also when the connections stay unused.


## Hosted object storage and cells (end-to-end test and hosted builds only)

Release builds still refuse `KYDRIVE_TENANCY=multi`. An explicit `kye2e` build accepts only
an HTTPS KyIdentity issuer under `.test`; it is for isolated suite fixtures, not deployment.
The private `kyhosted` build runs only `KYDRIVE_TENANCY=multi` and accepts only
`https://id.krotri.app` or `https://id.staging.krotri.app`; no public image carries it.
Single-tenant installs keep their existing filesystem storage.

**Deploy the release that adds sign-in refresh claims (migration 22) without overlapping
versions.** An older replica ignores the claim a newer one commits before it presents a
KyIdentity refresh token, so the two side by side can present one spent token twice, and
KyIdentity then revokes that sign-in's family. Before that rollout, scale the Drive Deployment
to one replica (with `maxSurge: 0` the one old pod stops before the new one starts) or set its
strategy to `Recreate`; restore the replica count and strategy once every pod runs the new
release. Later releases roll as usual. See [VAULT-INTEGRATION.md](VAULT-INTEGRATION.md).

**Deploy the release that keeps an erased member's public key without overlapping versions.** An
older replica still deletes that key, and the encrypted workspaces the member was in then open for
nobody. Stop every older replica before the first new one starts (scale to one with
`maxSurge: 0`, or `Recreate`, as above).

**Upgrade hosted fixtures to drive schema 45 offline.** Drain and stop every Drive replica
before starting the new build, and bring all replicas back on the new version. A running
older replica does not count the new upload reservations and must not share this database.
Pre-upgrade sessions remain resumable without a reservation; cancel and reopen to reserve
before transferring more bytes. Single-tenant installations use their normal upgrade path.

A hosted fixture requires retained external keys (as described above), PostgreSQL, and:

| Variable | Value |
| --- | --- |
| `KY_CELLS` | 1–32 unique home-region slugs, comma-separated; each `^[a-z][a-z0-9-]{1,31}$` |
| `KYDRIVE_S3_ENDPOINT` | Bare HTTPS origin; HTTP is accepted only on loopback for fixtures |
| `KYDRIVE_S3_BUCKET` | Existing bucket; the server does not create it |
| `KYDRIVE_S3_REGION` | Signing region, default `us-east-1` |
| `KYDRIVE_S3_ACCESS_KEY` | Access key ID |
| `KYDRIVE_S3_SECRET_KEY_FILE` | Private credential file; alternatively `KYDRIVE_S3_SECRET_KEY` |
| `KYDRIVE_S3_PATH_STYLE` | Boolean, default `true`; set false for virtual-hosted bucket addressing |
| `KYDRIVE_S3_PREFIX` | The app's first key segment, default `kydrive`: lowercase letters, digits, `.`, `_` or `-`, no slash, no `..`. Set but invalid or empty fails startup |
| `KYDRIVE_S3_HEDGE_DELAY` | Hosted blob PUT delay (Go duration, default `800ms`; `0` disables). Change it by restarting the replica with the new value; no rebuild or replica fingerprint rotation is required. |

Conflicting secret sources and incomplete storage settings fail startup. Secrets are never
logged. Single mode refuses hosted settings, and the old `KY_REGION` name is refused.
Replicas share the endpoint, bucket, region, addressing mode, key prefix and sorted cell list in the
configuration fingerprint; credential rotation does not change the destination identity.

Every object is under `<KYDRIVE_S3_PREFIX>/cells/<home_region>/orgs/<org_id>/` (owner, 2026-11-28: one bucket per cell can serve every suite app; a KyDrive purge, list or GC never addresses keys outside the prefix, `TestS3PurgeLeavesAnotherAppsObjectsInASharedBucket`; no live hosted install existed, so no object moved): `blobs/`, `staging/` or `view/`. The home is fixed after KyIdentity assigns it. The replica configuration check must approve the cell list before activation; a refused
startup leaves serving cells and directory freshness untouched. Dropping a
cell at a validated restart immediately blocks its existing principals and exports; a regioned KyPost
peer resolves only through that org's `home_region`.

The bucket needs an enabled lifecycle rule for the whole bucket that aborts incomplete multipart
uploads after at most 3 days (`AbortIncompleteMultipartUpload`, `DaysAfterInitiation`). A killed
process leaves such uploads; they cost storage and appear in no list of objects. No write of KyDrive
lasts longer than three hours, so never set less than one day. Setting a lifecycle configuration
replaces the whole one: add the rule to those the bucket has.

A file larger than 64 MiB goes to the bucket in parts while it arrives, so an upload takes at most
64 MiB in `<KY_DATA_DIR>/object-spool`. Drafts a killed process left there are removed hourly, once
they are over two and a half hours old.

Only a sealed blob of at most 64 MiB gets a hedged PUT. A primary still pending at the
configured delay can start one second PUT, with the same key and sealed bytes. The first
successful S3 response wins; the server cancels the other request before returning to
metadata publication. SDK retries are unchanged. Each replica allows at most one in-flight
hedge across all organizations and buckets. If the slot is busy, the upload continues
without a hedge; it does not queue for one. Staging, caches and multipart are unchanged.

`S3 PUT hedge:` log events provide counters (`event=started`, `hedge_won`, `primary_won`,
`cap_rejected`, with process-lifetime `total`). A win is counted only for a race that
started; `started` and wins are logged when the race ends. Events have sealed byte counts
but no object identifiers. Track them by replica; `started` also counts races that fail.

A cancelled request may already have committed. In a versioned bucket, two commits leave
one extra noncurrent version with the same bytes. Use the cell's 32-day noncurrent-version
lifecycle, subject to the [capsule retention requirements](RESTORE.md). Budget the sum of
`sealed_bytes` on `started` events across all replicas over 32 days as extra provider storage
if every hedge commits; allow additional headroom for SDK retries after ambiguous responses.
For example, 10 GiB/day of hedged bytes adds up to 320 GiB before that retry allowance.
These copies affect the provider bill, not logical tenant quota. Check actual noncurrent
bytes against the estimate during cell qualification.

An org purge hides every current object under the org prefix with plain deletes, which leave
delete markers. The server never deletes an object version or a marker, so it needs
`s3:DeleteObject` and `s3:GetObjectVersion` but not `s3:DeleteObjectVersion`, matching the
hosted policy; `bulk-restore` writes only fresh names (RESTORE.md). The deposit does not need
`s3:GetBucketVersioning` either: it checks versioning with a probe object. The bucket's 32-day noncurrent-version lifecycle is the only thing that erases
the hidden bytes. Until then they are sealed under the org key, which the purge destroys.
Member erasure and file purges also use plain deletes.

An org purge or a member erasure is dated only once nothing written for it can still land. On
a multi-tenant deployment every blob or upload-chunk write must start publishing within 2 hours of its
request's start (`MaxWriteAge`; an older upload gets 408 and must be sent again), and its S3
publish must end 30 minutes after that at the latest. Single-tenant installs have no such
limit. An S3 publish's own deadline is 30 minutes plus the object's size at 4 MiB/s. A purged
org's prefix is hidden again on every pass, and dated only by a hide that begins after that
window, plus five minutes, and finds no current object. The erasure's
recorded blobs, and the member's upload staging (their unfinished file, vault and public-link
uploads, removed at erasure), are confirmed hidden only after that window, plus five minutes,
has passed.
The date then waits for the first successful orphan sweep that covers the window. The sweep
runs hourly and leaves everything younger than the window alone, so the date appears about six
hours after the erasure.

The clean-up runs beside the reading of KyIdentity's organizations, so slow storage never makes
`/readyz` report `"tenancy_sync":"failing"`. When no clean-up pass ended without an error for an hour,
the server logs `ALERT clean-up:` once an hour and goes on trying.

A storage failure does not hold back the purge. The org's rows and key go, and the org is
marked purged without a storage estimate. Later passes hide the objects again. Platform staff read
`GET /api/drive/erasure-status?org=<id>` or `?subject=<KyIdentity subject>`. The response is
`{"done": bool, "storage_erasure_due_at": RFC 3339, "storage_erasure_due_basis":
"conditional_lifecycle_estimate"}`, and the date is absent until the objects are confirmed
hidden. It is a conditional estimate, never a deletion receipt or a latest deletion time: it
holds only while the bucket's 32-day noncurrent-version rule is in force and the provider
does not commit a write after KyDrive gave up on it. KyDrive cannot prove the second, so it
records every S3 publish in its database before sending it and clears the record only once
the service confirms it. If the database cannot take the record, the upload is refused and
sent again by the client. A failed, timed-out or interrupted publish stays recorded, is
hidden before any date in its org, and is rechecked for 32 days; a dated purged org's prefix is looked at again every six hours until it was found empty after its date, and once after a restart. An object found current again is
hidden, its dates are withdrawn and given again later, and the server logs
`ALERT storage:`, raises the `kydrive_storage_reappeared` counter and writes a
`platform.storage_reappeared` platform event. Clocks of replicas, the worker and the
provider are assumed within five minutes of each other. Erasures recorded before this release
stay undated. Provider-managed backups need their own retention policy and become
unreadable when the org key is destroyed.

**What stays of an erased member.** Four things name them, and none of them opens a file:

- their account ID in the signed records of every encrypted workspace of others that they were in or
  changed: its members, and who made which change;
- while such a workspace exists, their public encryption key and the public record of its replacements.
  The other members need both to check that history and open the workspace. The `member.erased` audit
  entry then ends with `vault_key=kept`. An hourly job deletes them once no workspace names the member
  any more. After a restore it waits until every encrypted workspace of the organisation has its history
  back or is deleted;
- the erasure list: KyIdentity's ID for the account, the organisation and the times;
- the activity log, with the account ID, for as long as `KYDRIVE_AUDIT_RETENTION` keeps it, and a request to
  close the account for at least a year.

The encrypted copy of their keys for the recovery key goes as soon as KyIdentity reports the erasure,
before the rest of their data.

The erased member gets no new key of an encrypted workspace: the next manager who opens it takes them
out, and until then the server takes no other change that gives out a new key. One exception: a manager
who has replaced their own key puts the new one in first, if no other manager can take anybody out.
Otherwise nobody could change that workspace any more.

Provider durability/read-after-write, cold-fetch costs,
restore against object storage, real desktop clients and hosted Office remain unqualified.
The existing single-tenant Restic bulk workflow is not a backup of hosted S3 objects.
