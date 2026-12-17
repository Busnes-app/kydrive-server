# objects

## Purpose
Stores KyDrive's named, immutable objects: blobs and resumable-upload staging. `Dir` and `DirTree` keep them as files. `Bucket` keeps them in an S3-compatible bucket for the hosted install (tenancy spec R2); the server selects it for hosted startup; single-tenant stays on files.

## Ownership
Owns the `Store`, `Draft`, `Object` and `Local` interfaces and the directory backend. Imports the standard library and AWS's S3 client (`aws-sdk-go-v2/service/s3`, whose modules are all AWS's).

## Local Contracts
- **Names.** A name is one path element that doesn't start with a dot. Callers choose names (blob IDs) and validate them first (`drive.BlobPath`). `Dir` refuses anything else with `fs.ErrInvalid`.
- **Publishing.** `Create` starts a draft; nothing is visible under any name until `Publish(name)`. `Publish` makes the bytes durable first, then replaces any object of that name. Blob names are always new UUIDs; cache entries are rewritten in place. A failed `Publish` must not be referenced by metadata; S3 can leave an unreferenced object if its commit response is lost. `Discard` is safe after `Publish`, so callers `defer w.Discard()`.
- **`Dir` writes files as KyDrive always has.**
  - A draft is a `.upload-*` temp file (mode 0600) in the store's directory, so `drive.SweepOrphans` finds what a crash left.
  - `Publish` fsyncs the file, renames it, then fsyncs the directory. If that last fsync fails, the new file is removed.
  - `Remove` deletes the named files, ignores missing ones, and fsyncs the directory.
  - The directory is created on the first `Create`.
- `Open` returns an `Object` (`ReaderAt`, `Size`, `Close`), which is all the sealed-blob reader needs; a missing name is `fs.ErrNotExist`. `OpenFile` wraps a file outside any store: only the single-tenant KYB1 format upgrade, which reads a blob file and its staged copy in place (`drive/upgrade.go`).
- `List` reports every entry, drafts included (dot names), with its last write time; a store never written to lists nothing.
- `Tree` (`DirTree`) is a set of Stores removed whole: resumable-upload staging, one `Sub` per session. `Sub` names follow the object-name rule, and a bad one yields a Store whose every call fails. `List` reports each Sub with its last change; `RemoveAll` deletes a Sub and its contents, and a missing one is already gone. `DirTree`'s subs are directories of its root, so staging stays `<data>/staging/<session>/<segment>`.
- **S3 (`NewBucket`, `Bucket.Store(prefix)`, `Bucket.Tree(prefix)`):**
  - The endpoint must be a bare `https://host[:port]`; `http` is accepted only for a loopback host (tests). A region, bucket, access key ID and secret are required. Credentials come from the config struct, never from the SDK's environment or file chain.
  - A draft is a file in the bucket's private local spool directory, uploaded on `Publish`: one PUT up to `partSize` (64 MiB), sent without waiting for `100 Continue`, else a multipart upload with parts sized to stay within 10,000, aborted on any failure, cancellation included (`TestS3PublishesInParts`). Either is atomic, so a reader never sees half an object. A process killed mid-upload leaves its parts until the bucket's lifecycle rule for incomplete multipart uploads removes them, so set one on the bucket.
  - `Bucket.BlobStore(prefix, delay)` is for freshly named, sealed blobs only. For single PUTs it can race one identical upload; a process-wide slot limits overlap across buckets and orgs. Only a successful SDK response completes publication; cancel the loser and let both calls stop using the spool before discarding it. Remote cancellation cannot undo a committed version. Keep `Store` and `Tree` unhedged for mutable keys and staging.
  - Slow `Publish` calls log elapsed time, whether multipart was used, and the outcome, not object names. This timing excludes local spooling. See `docs/DEPLOYMENT.md` for hedge counters and the noncurrent storage estimate.
  - `Open` GETs the first 4 MiB window (`readAhead`) with no HEAD; its reply gives the size and the ETag every later ranged GET is pinned to, so an object replaced meanwhile fails instead of mixing versions (`TestS3PinsTheVersionOpenRead`). Only an empty object (`InvalidRange`) is HEADed. The window before a jump is kept, so the sealed reader's final-chunk check does not refetch the start; a sequential stream holds one window.
  - A Tree's Sub is the key prefix `<prefix><name>/`; `List` dates a Sub by its newest object, and an empty Sub is not listed (S3 has no empty directories).
  - Errors name the operation, the key and the service's error code, never a request or the secret; NotFound and NoSuchKey are `fs.ErrNotExist` (`TestS3ErrorsNeverCarryTheSecret`).
- **The hosted key never deletes a version.** The ky-kubernetes `cell/backup/policies/app.json` policy denies `s3:DeleteObjectVersion`, which covers removing a delete marker. Only the bucket lifecycle erases versions: noncurrent versions expire after `NoncurrentRetention` (35 days).
  - Every server path deletes with plain deletes, which write markers.
  - `Bucket.HidePrefix` (org purge) lists the current objects under a prefix and deletes them in batches, with no `VersionId`. `Bucket.PrefixEmpty` lists one key to report whether any current object remains; hidden versions and markers do not count. `Bucket.HideKey` HEADs one key, plain-deletes it if current and HEADs again to confirm (`TestS3HideKeyUnderHostedPolicy`).
  - `Bucket.SetJournal(j)` journals every S3 `Publish` (single, hedged or multipart) by key relative to the app prefix: `WriteJournal.Begin(key, deadline)` before any request (an error refuses the publish, nothing sent), `End(key)` after the service confirmed it (an error fails the publish). A failed, timed-out or interrupted publish stays journalled, since cancelling a request does not prove the service discarded it (`TestS3JournalFailsClosed`, including a commit after the client gave up). Failures are logged with the key.
  - `Bucket.PurgePrefix` erases every version and marker. The server never calls it; it is for test cleanup and keys with version rights.
  - Tests that need the hosted policy put `s3test.HostedPolicy` in front of the test S3 server. That proxy enforces `app.json` for the requests KyDrive sends. It allows object get, get-version, put (including copies, parts and multipart start or complete), plain delete, `AbortMultipartUpload` and `ListMultipartUploadParts` under `<app>/`, and list and list-versions with a prefix under `<app>/`. It answers 403 to everything else: version deletes, the bucket's upload list, bucket configuration reads and writes, and other buckets or prefixes.
  - `Before`, `After` and `Refuse` hooks let tests race a write, act after the service has committed a request, or fail one (`TestS3HidePrefixUnderHostedPolicy`).
  - A failed multipart upload is aborted at once on its own bounded context; the bucket lifecycle aborts what a crash leaves after 3 days.
  - `Publish` on S3 runs under a hard deadline, hedged and multipart uploads included, so no write of a draft can land later (`TestS3PublishHasADeadline`). The deadline is `PublishTimeout(size)`: the `PublishLimit` floor (30 minutes) plus the size at `PublishRate` (4 MiB/s; about 73 minutes for the 10 GiB `KYDRIVE_MAX_FILE_SIZE` default, `TestPublishTimeoutScalesWithSize`). An earlier context deadline ends it sooner: multi-tenant writes get one from `drive.FenceWrites`, which keeps them inside `drive.WriteFence`.
- **Pins (`Bucket.Versioned`, `Pins`, `CheckPin`, `ReadPin`, `PinStore`)** serve the multi-tenant backup. None writes a name the drive uses.
  - `Versioned` is nil only when the bucket keeps a deleted object's version. The hosted key may not call `GetBucketVersioning`, so it probes: it writes `<app>/versioning-probe/<random>`, plain-deletes it on a bounded context, and lists that key's versions (`TestS3VersionedProbesUnderHostedPolicy`). Each probe leaves one version for the lifecycle.
  - `Pins` lists the current version of each object directly under a prefix; a deleted object has none.
  - `CheckPin` HEADs one version and compares its size, writing nothing.
  - `ReadPin` (the drill) GETs the pinned version whole, checks its length, and checks its MD5 against the ETag when the ETag is an MD5 (`TestS3ReadPinWritesNothing`).
  - `PinStore(prefix, versions)` is a read-only `Store` whose `Open` reads the named pinned version (`s3Object.version`), so `drive.OpenBlob` can decrypt it for a restore (`TestS3PinStoreReadsThePinnedVersion`).
- `ScopedStore`/`ScopedTree` select an org namespace through `Scope`/`ScopeTree`. Unscoped reads and writes fail closed; maintenance alone enumerates/removes all served namespaces by generated UUID. `Each`/`EachTree` visit each namespace in turn, so a sweep removes an object in the namespace it listed it in, never across every org (F12). `Tree.RemoveAll` removes nested objects recursively, including an org's staging sessions and derived caches.
- Runtime keys are `<app>/cells/<home_region>/orgs/<org_id>/<kind>/<object>`; `Bucket` prepends `<app>/` (`S3Config.Prefix`, `KYDRIVE_S3_PREFIX`, default `kydrive`, `ValidAppPrefix`) in `Store`, `Tree`, `HidePrefix` and `PurgePrefix`, so nothing addresses another app's keys in a shared bucket (`TestS3PurgeLeavesAnotherAppsObjectsInASharedBucket`); `internal/api/objects.go` resolves authoritative cells through the drive store. The private spool contains sealed drafts only.
- `Local` adds `Root()`, the directory itself. Only single-tenant maintenance jobs use it: legacy sealing, the KYB1 format upgrade (both rewrite a file in place), and Restic's single-tenant bulk backup, which reads files.

## Verification
- `go test ./internal/objects` runs `contract` against `Dir` and `treeContract` against `DirTree`; every new backend must pass the same functions.
- With `KY_TEST_S3_ENDPOINT`, `KY_TEST_S3_BUCKET`, `KY_TEST_S3_ACCESS_KEY` and `KY_TEST_S3_SECRET_KEY` set, the same contracts run against S3. CI's `postgres` job starts SeaweedFS (pinned by digest; it checks signatures, so the wrong-secret test is real) from `.github/ci/seaweedfs-s3.json`.

## Child DOX Index
None.
