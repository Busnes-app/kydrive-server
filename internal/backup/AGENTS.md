# Backup

## Purpose
Adapts the scaffold to `github.com/Busnes-app/ky-primitives/recoveryclient`, which owns the
KyRecovery pairing, sealing, deposit, restore and drill contract. This package supplies only
what differs per product: a `Settings` adapter over `store.SettingsStore`, a `Sealer` under the
deployment key, the payload the scaffold seals (`Collect`), and the drill's verification
checks (`Checks`).

## Ownership
Owns the settings adapter (`settings.go`), payload collection (`payload.go`), and restore-drill
checks (`drill.go`), serialized drill entry point and locks (`run_drill.go`), Restic bulk binding and pruning (`bulk.go`) and the bulk retention policy (`retention.go`). It holds no private key, no share, and no pairing state of its own — those
live in `recoveryclient` and in the settings rows it reads and writes through the adapter.

## Local Contracts
- `Settings` maps `store.ErrNotFound` to `recoveryclient.ErrNotFound`; every other error passes
  through unchanged.
- `NewSealer` seals the KyRecovery token under the deployment key with label
  `kydrive-server:setting:kyrecovery_token`, domain-separated so a row copied from another
  setting will not open.
- `Collect` snapshots SQLite with the lib's `SQLiteSnapshot` (`VACUUM INTO`; the store runs in
  WAL mode, so a plain file read misses uncheckpointed commits), multi-tenant PostgreSQL with
  `store.SnapshotPostgres` into a private `<data dir>/snapshot-*` file (the same member, so
  drills and restore are unchanged), and returns `ErrNoDatabaseSnapshot` for any other driver
  or mode (single-tenant PostgreSQL included), so a capsule without a consistent database is
  never sealed. A snapshot over `capsule.MaxFileBytes` (64 MiB, `dbPartBytes`) is sealed as
  ordered members `data/ky_server.db.000-of-NNN` ... each within it; one that fits stays the
  single `data/ky_server.db` member. The bulk manifest is split the same way
  (`data/drive-bulk.json.000-of-NNN`). The library limits are never raised. `Collect` logs a
  warning once its members pass 80% of `capsule.MaxExpandedBytes` (256 MiB); `SizeWarning`
  gives the status route the same warning for the live database file. It also carries the encryption key (`data/encryption.key`, required — without it
  the restored files and names are unreadable), the TLS pin identity seed (`data/identity.key`,
  hex, whenever `Security.IdentityKey` is set; without it a restore re-keys every device;
  `TestCollectCarriesTheIdentityKey`, `cmd/server` `TestRestoreKeepsTheIdentityKey`) and the
  pinned recovery public key (`data/recovery.pub`, only when paired).
- `JoinDatabase(dataDir)` reassembles parts into `ky_server.db` (and `drive-bulk.json`) and
  removes them before anything opens them; with no parts it does nothing. It refuses a missing, extra or
  renumbered part and parts beside a different whole database (`ErrDatabaseParts`). In a capsule `restore`, `recoveryclient.Restore` joins the same names first and refuses such a set with `recoveryclient.ErrSplitParts` before this runs; a whole
  database that begins with exactly the parts left (all of them, or the leading run a removal
  stopped in, since parts are removed last first) is a join interrupted after publishing, so it
  removes them and succeeds. Only `ky_server.db.NNN-of-NNN` and `drive-bulk.json.NNN-of-NNN` names are parts. `Checks`,
  `RestoreBulk` and `cmd/server` `resetRestored` (capsule `restore` and `restore-reset`) call
  it first (`TestBulkManifestSplitsAcrossMembers`).
- `Checks(dir, opened)` reads the opened capsule's manifest, normalizes JSON lists and
  fails malformed or incomplete recipes. Required files include all capsule members and
  the database, settings and encryption key (a split database's or manifest's parts count as
  the whole file); SQLite integrity and required environment
  checks cannot be disabled. File checks accept only clean relative manifest members;
  SQLite opens read-only and missing/empty databases fail.
- HTTP and CLI call `RunDrill`, which holds an OS advisory lock on `<data dir>/drill.lock`
  across scratch preparation and the library drill. Contention returns `ErrDrillBusy`;
  closing the descriptor or process exit releases ownership. Keep the lock file in place.
  The Unix lock matches the Linux container deployment.
- `DrillRoot` is `Backup.DrillDir` (`KY_DRILL_DIR`, default `<data dir>/drill`) and forced to 0700; `RunDrill` bounds the whole drill, bulk restore included, by `Backup.DrillTimeout` (zero, in literal configs, is unbounded); opened payloads stay in the
  library's private, disposable subdirectories. Drills use throwaway keys, not custodian shares.
- `Members` names what `Collect` would seal now, for the status route and the screen; keep
  the two in step.
- `GET /api/settings`'s `extra_settings` never carries `kyrecovery_token_enc` or a legacy
  plaintext `kyrecovery_token`; the filter drops every key with the `kyrecovery_token`
  prefix, so a rename in the lib cannot leak. An admin sees the paired `kyrecovery_url`,
  never the credential.
- Pairing, the write-once key pin, `Run` (one seal, every destination), the schedule, local
  copies and their pruning, drill mechanics, restore and the decrypt guard are the lib's;
  their contracts are in the `recoveryclient` README. `client_test.go` pins only what this
  package's wiring buys: `KY_BACKUP_ALLOW_PRIVATE_RECOVERY` admits RFC1918 and CGNAT and
  nothing else.

- `Collect` also seals `config/integrations.json` with session, OIDC and SCIM secrets and any configured self-hosted SSO email domains. Keep this member out of responses and logs.
- A drive with versions requires `KYDRIVE_BULK_BACKUP_REPOSITORY` (a path outside its primary data directory, or offsite S3 or rest-server). Restic encrypts/deduplicates the exact blobs referenced by the SQLite snapshot; `data/drive-bulk.json` binds snapshot ID, blob UUIDs, sizes and SHA-256 digests to the sealed capsule.
- Multi-tenant (finding 5): `Collect` calls `CollectPinned`, not Restic. It lists each referenced org's `cells/<home>/orgs/<org>/blobs/` and writes a version 3 `drive-bulk.json`: each file carries `org` and its S3 `version`, no snapshot or root. It refuses an unversioned bucket (`objects.ErrNotVersioned`) and a referenced blob without a current version at the org's sealed size (`drive.OrgSealedSize`). `RestorePinned` first checks every pin against the restored database. With `check` (drills) it writes nothing: it HEADs each pinned version, then reads the smallest one back whole (`Bucket.ReadPin`).
- `bulk-restore` (`RestorePinned` without `check`) needs the cell's live primary (`KY_RESTORE_LEDGER_DSN`; `cmd/server` refuses without it). **Erasure fence (`restorefence.go`, `drive/restorefence.go`):** after checking the ledger database is this capsule's cell (`sameCell`), it takes the live cell's `restore_fence` (`acquireFence`, lease `fenceLease`, 2 h), renews it before every copy and at its end, and leaves it held for the import. While it binds, the live cell records no member erasure (`store.EraseDirectoryUser` closes the account, records a `held_erasure:<subject>` server setting that `ApplyDirectoryUser` refuses an active update against, and returns `drive.ErrRestoreFenced`; the poll closes the rest of its batch and keeps `erased_since`; recording the erasure later drops the hold), and runs no `EraseMembers`, `PurgeOrgs` or `ReconcileWrites`. An org deletion is recorded at once (the org is no longer served); the restore's next ledger read applies it, and `orphanDone` hides every copy it made for that org, keeping its done mapping. A deletion after bulk-restore finished makes `BeginImport` refuse until bulk-restore runs again (`TestRestoreFenceOrgDeletedBeforeImport`). Each recorder locks its table ROW EXCLUSIVE before reading the fence, and `ReadLedger` locks both SHARE as its first statement (the repeatable-read snapshot follows the lock), so no erasure is recorded unseen (`TestReadLedgerSeesARecorderItWaitedFor`). Every fence write (`updateFence`: acquire, renew, mark imported) is one serializable transaction run through `qmark.Retry`, so a serialization failure or deadlock reruns it; its errors name the step and the SQLSTATE (`qmark.SQLState`), never the server's message or connection details (`TestRestoreFenceRetriesASerializationFailure`). A fence write that still fails after the last copy leaves that copy current and the restore unfinished (`BeginImport` refuses); a rerun within the lease finishes it (`TestRestoreFenceFailureAtTheEndIsRepairedByARerun`). The fence's holder is journalled before `acquireFence`; a refused acquire clears it, so a retry takes a fresh fence instead of aborting (`TestRestoreFenceRefusedThenRetried`). A lapsed lease aborts the restore (`orphanAll` then `settle` hide every copy; `Aborted` refuses reruns and import); every copy was also recorded in the live cell's `drive_unresolved_writes`, which hides it there before any storage date. `migrate-postgres` calls `BeginImport` (renews the fence, requires `Finished` and the same `ledgerHash`) and, after the import commits, its `finish` marks the fence `imported`, which binds for good on the superseded database. The finished restore deletes `erased_since`, `orgs_since` and `orgs_fresh_until` and sets `restore_replay` in the opened database, so the restored cell reads every held erasure from KyIdentity before it serves an org. `ReadLedger` reads erasures, deleted orgs and every org in one repeatable-read transaction and refuses a standby (`pg_is_in_recovery()`); `sameCell` refuses a ledger that does not know every org of the capsule. The ledger is read first, again before each copy (`refresh`) and again inside each repoint transaction just before commit; a change is applied at once (`applyLedger`), and `orphanDone` puts every earlier copy it left unreferenced back into the journal for `settle` to hide. A final read follows the last copy. It holds an exclusive `flock` on `<opened>/data/.bulk-restore.lock` and opens the opened database as a `drive.Store` (`store.RecordedTenancy`), with immediate transactions (`_txlock=immediate`).
  - `applyLedger` first marks each org the ledger reports deleted `deleted` (none of its blobs is restored) and copies the ledger's `drive_erasures` rows in, then runs `drive.EraseMembers` on the opened database (shared items handed on, the rest removed, as live). An erased member whose kysignon account survives (org not active) refuses the restore. Only the references left after that are restored: the manifest must cover them (a subset).
  - Every S3 write goes through `objects.WriteJournal` (`restoreWrites`): the key is listed in the restore journal's `own`, then recorded with `drive.RecordPendingWrite` in the opened database's `drive_unresolved_writes` before it is sent. `restoreWrites.End` clears nothing: the record is deleted only inside the repoint transaction that references the copy, so a copy that is unwanted, or whose process stops before its repoint commits (`TestPinnedRestoreCrashBeforeRepoint`), stays recorded. `settle`, at the start and end of every run, hides each of this run's recorded keys with `Bucket.HideKey` (3 attempts; keys already hidden are checked again), records the latest hide, and fails the restore while any stays unconfirmed. Before a run reports success, an unconfirmed copy (`End` never ran for it) is checked again `commitSettle` (5 min) after its latest hide, for a late commit by the service (`TestPinnedRestoreHidesALateCommit`). The repoint transaction also records the blob done (`bulk_restore_done:<old>` in the opened database's `server_settings`, read back by `loadDone`), so a stop after it commits loses nothing (`TestPinnedRestoreCrashAfterRepoint`). The rows stay for the cell's `ReconcileWrites` to recheck after import.
  - Never writes a name the drive uses. Every pin still needed is checked before anything is written. For each blob, `resealPin`:
  - reads the pinned version through `Bucket.PinStore` and decrypts it under `drive.OrgKeysIn` (the opened database's org key, unwrapped under the capsule's `data/encryption.key`);
  - seals it again under a fresh name with `drive.WriteBlobContext` (a sealed blob opens only under its own name) and checks the plaintext digest and size against the manifest;
  - reads the exact reference rows first (`refsOf`: table, rowid and org of each `drive_versions.blob`, `drive_vault_versions.blob` and `drive_vault_editor_blobs.checkpoint_object`), all of which must be in the blob's org;
  - in one immediate SQLite transaction, re-reads that set, requires it unchanged, and repoints each row by rowid (`WHERE rowid=? AND col=old`, exactly one row each). Otherwise the blob is skipped and reported, and its copy recorded for `settle` to hide.
  - `data/drive-bulk-restore.json` (`done`: old name to new; `own`: every key this restore began) makes a rerun skip finished blobs; the manifest check reads references through `done`.
  - `TestPinnedBulkBackupInMultiMode` (PostgreSQL and `KY_TEST_S3_*`, behind `s3test.HostedPolicy`) covers a failed write (nothing repointed or revived), a write to the old name mid-restore (kept), a rerun (no writes) and a reference changed mid-copy (skipped, copy hidden). `TestPinnedRestoreAppliesTheErasureLedger` (a member erasure and an org deletion after the deposit write nothing; no ledger refuses), `TestPinnedRestoreJournalsItsWrites` (a PUT the service commits after the client timed out is hidden before return, checked once every late write has been answered; a failed hide fails the restore until a rerun) and `TestPinnedRestoreRepointIsExact` (a reference row replaced at the same count is not repointed), `TestPinnedRestoreAppliesAnErasureMidRestore` (an erasure recorded during the first copy: that copy is not repointed and is hidden, the next blob is never written), `TestPinnedRestoreRefusesAForeignLedger` (nothing fenced on another cell), `TestRestoreFenceHoldsErasuresThroughImport` (erasures during the copies, between the last copy and the import, and during the import are held) and `TestRestoreFenceLapseAbortsAndHides`. The deposit's versioning check is a probe (`Bucket.Versioned`).
- `drive-bulk.json` is version 2: each file carries `sealed`, and a sealed blob is checked at a size `drive.StoredSizeOK` allows (KYB2, or KYB1 until migration) and decrypted to verify its plaintext digest. `RestoreBulk` accepts version 1 (plaintext blobs only) and version 2; restore decrypts with the key the capsule carries.
- `RestoreBulk` compares manifest references with the restored database and authenticates/verifies every file before publishing a new blobs directory. Drills perform this restore in scratch space. Before calling restic it refuses when the target's filesystem (`statfs`, `freeSpace` seam) has less than the manifest's on-disk bytes plus 10% and 64 MiB free.
- `Collect` bounds itself by `Backup.CollectTimeout` (recoveryclient calls the collector without a context); restic runs under `CommandContext`, so the timeout kills it. The HTTP deposit collects on `Server.collecting` and the scheduler on the server context: shutdown cancels a deposit still collecting (nothing has left the server), so `backupWaitTimeout` covers only sealing and upload.
- `CollectBulk` records verified blobs in `<data dir>/bulk-verified.json` (blob row plus file mtime). A blob whose row and mtime match is only size-checked; others are decrypted and hashed. The whole set is re-verified when the record is missing, unreadable or its full pass is over 7 days old. A failure to save the record is logged.
- Bulk snapshots are tagged `kydrive` plus the `Collect` purpose (`deposit`, `drill`, `export`); older ones carry only `kydrive`.
- `PruneBulk` is opt-in, off by default, never forgets the newest KY_BACKUP_KEEP deposit snapshots. KyRecovery-held capsules older than the policy may name forgotten snapshots: set the policy to outlive KyRecovery's retention. An append-only rest-server or Object Lock repository refuses prune by design. It runs three `restic forget --group-by ''` passes, then always `prune` (so a run killed after forget is finished by the next): deposits keep the policy plus `--keep-last KY_BACKUP_KEEP`; every non-deposit snapshot outside the policy horizon (max of days, 7×weeks, 31×months) goes, except the newest KY_BACKUP_KEEP of any kind, which covers untagged ones a retained local copy names; drill snapshots go after a day. Every drill writes one (the manifest it restores must name a snapshot of the live database); deduplication makes it metadata-sized, and with pruning off it stays until the policy is turned on. Restic's `--keep-daily` counts days that have snapshots, so per-tag grouping would never age out legacy or rare export snapshots.
- `PruneBulkIfDue` (scheduler, after a successful scheduled deposit) runs it at most once per 24 hours and records every attempt, success or failure, in `bulk_last_prune`. The policy is the `bulk_retention` setting; all zero is off.
- `repository.go`: `bulkRepository` reads `KYDRIVE_BULK_BACKUP_REPOSITORY` (`parseLocation`: an absolute path outside the data directory, or `s3:`/`rest:` with `https://`, a host, and no userinfo, query or fragment; `http://` only when `KY_ENV` is development or unset, matching config) and `KYDRIVE_BULK_BACKUP_CREDENTIALS_FILE` (`readCredentials`: no access for other users, `KEY=VALUE` lines, keys only from `credentialKeys`, none repeated, no control characters) on every use. `Repository.String` is the URL alone. `resticCommand` drops the server's `RESTIC_*` and `AWS_*` variables and adds only the repository's credentials and password; `redact` replaces secret values (`secretKeys`, not usernames or regions) in restic's stderr before it reaches an error. `Collect` seals `KYDRIVE_BULK_BACKUP_REPOSITORY` and `KYDRIVE_BULK_BACKUP_CREDENTIALS` into `config/integrations.json`; `CapsuleRepository` reads them back through the same checks. The drill and `bulk-restore` without `-repo` restore from the capsule's repository; capsules without one fall back to the environment (drill) or require `-repo` (CLI). `TestBulkRepositoryLocations`, `TestBulkCredentialsFile`, `TestResticEnvironment`, `TestCapsuleRepository`, `TestRestoreFromTheCapsuleAlone`.
- `CheckBulk` runs `restic check --read-data-subset=5%` under `bulk.lock` (busy: `ErrBulkBusy`); `CheckBulkIfDue` (scheduler, after `PruneBulkIfDue`) runs it at most every 7 days when a repository is configured and records every attempt in `bulk_last_check`, audited as `backup.bulk_check`. The status route returns `bulk_last_check` and `bulk_repository` (or `bulk_repository_error`). `TestCheckBulkIfDue` damages every pack and expects the failure recorded.
- The Restic password is `hex(DeriveKey(deployment key, "kydrive:restic"))`; `bulk-init` uses it. Repositories initialized before it use `hex(deployment key)`. `CollectBulk` and `PruneBulk` call `openRepository` first: when the raw key still opens the repository it adds the derived key (`key add --new-password-file /dev/stdin`, opened with the raw key), then removes the raw key's ID with the derived password; reruns finish an interrupted move, other keys are untouched, and a failed removal is logged, not fatal. `RestoreBulk` (CLI and drill) never changes keys: it tries the derived password and falls back to the raw key when restic reports a wrong password (exit 12 from 0.17; exit 1 with "wrong password or no key found" in 0.16, which CI installs). Both derive from the raw key the capsule carries.
- `InitBulkRepository` (`bulk-init`) probes with `restic cat config`: a repository the derived password or the raw key opens is left unchanged (the next backup moves a raw key); one neither opens returns `ErrForeignBulkRepository`; any other probe failure is treated as absent and `restic init` runs, which never overwrites. `TestInitBulkRepositoryIsIdempotent` (fake runner) and `TestBulkInitRerun` (real Restic, repository bytes unchanged) pin it.
- `OneRun` holds the `backup-run` replica lease (`store.OnOneReplica`) around one deposit: the scheduled run with its prune and check, the admin route and CLI `deposit`. Contention returns `recoveryclient.ErrInProgress` without collecting; the collector and bulk prune/check get the lease's context, so session loss cancels collection while sealing and upload finish. Single mode runs directly, as before.
- `<data dir>/bulk.lock` serializes bulk repository use across processes: `CollectBulk` and `RunDrill` (around the drill's bulk restore) wait for it; `PruneBulk` returns `ErrBulkBusy` and the prune is skipped until the next deposit. Release such a lock with `LOCK_UN` (`lockFile`), not only by closing: a program being started has a copy of the file and would keep it. `restic` failures carry the tail of its stderr.

- Local bulk snapshots include sealed vault revisions and committed editor checkpoints from the database snapshot.
  Their bulk digest authenticates client ciphertext. CryptPad live history needs its own
  coordinated snapshot.

## Verification
- `go test -v ./internal/backup/...` covers decoded seal/open checks, malformed recipes,
  subprocess lock contention/exit, scratch cleanup and the synthetic KyDrive pairing fixture
  in `testdata/pairing-kydrive.json`. The fixture uses a 32-byte 0x01 deployment key and retains
  no recovery private key.
- `split_test.go` pins a database over the real 64 MiB member limit sealing as parts the
  library accepts and reassembling byte-identical, many parts at a lowered `dbPartBytes`,
  refusal of a missing part, gap, duplicate or whole-plus-parts, and the 80% warning;
  `cmd/server` `restore_test.go` restores a split capsule and refuses one missing a part.
- `repokey_test.go` pins the key move against a fake runner (`runRestic` seam), including interruption after add and during add; `TestBulkRawKeyRepositoryIsMoved` checks it with real Restic.
- `bulk_test.go` also pins that an unchanged blob is not re-read until the weekly full pass, that `KY_BACKUP_COLLECT_TIMEOUT` kills a hung `restic` (a fake on PATH) and that a restore without free space is refused before publishing.
- `bulk_test.go` needs `restic` on PATH (it skips otherwise; run with `-v` and confirm it did not skip). It pins that a purged blob
  leaves the repository after prune (`restic list blobs`, `check --read-data`), the newest capsule still restores, an off policy
  forgets nothing, legacy and drill snapshots age out, and `bulk.lock` contention.

## Child DOX Index
None.
- Hosted builds refuse `bulk-restore` unless `KYDRIVE_HOSTED_BULK_RESTORE=on` (`config.HostedCommand`): hosted bulk restore is off until it is qualified.
