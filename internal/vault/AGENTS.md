# Vault protocol

## Purpose
Owns membership verification and the witness protocol. See the [vault runbook](../../docs/VAULT-INTEGRATION.md).

## Local Contracts
- Sign each record type with its own hybridsig domain. Membership uses a manager's pinned
  hybrid signing key. KyDrive signs receipts only after the store commits the record.
- A vault is of one `Kind` for good: `Workspace` or `People`, each with its own domain. Whoever
  checks a record says which kind it expects (`Kind.Verify`), so nothing a server says can turn one
  into the other. The server stores the kind with the vault and with each record
  (`internal/drive/people_folders.go`) and takes no record of another.
- `FolderName` is a people folder's name, sealed by a manager and signed over the head it was
  written at. The server checks the signature and reads nothing.
- Witness checkpoints bind the exact log ID, sequence, hash and issue time. A delayed response
  must not renew a superseded head. The witness signs only extensions or the exact current head.
- `Checkpoint.CheckAge` is the only copy of the time rule (less than `MaxCheckpointAge` old, at most
  `MaxCheckpointAhead` ahead; why: native clients spec §4.3); never compare `issued_ms` with a clock
  by hand. `VerifyCheckpoint` checks the time last, so `ErrClock` means that head and signature
  are right. `ErrClock` still refuses: it only lets a caller say what is wrong.
- The witness receives opaque hashes and keeps its own durable state and distinct signing key.
- Every head change bumps `witness_counter` in the same transaction. No checkpoint is answered
  (`Advance`, retries included, or `Current`) until the marker file outside the database holds
  the database's counter. `OpenWitness` refuses a database
  behind the marker, without a marker or without the counter; only `RestoreWitness` accepts
  one, and `InitializeWitness` refuses an existing marker.
- `Witness` verifies receipts outside `w.mu`, group-commits up to 64 concurrent `Advance` calls
  across distinct logs (at most one request per log per batch; additional requests for the same
  log wait for the next batch) in one SQLite transaction and rollback-marker sync (isolating
  per-caller conflicts and bumping `witness_counter` by the batch's committed head changes),
  hands batch leadership to the next live waiter after each single-batch commit so leaders are
  never starved under sustained load (and prefers a ready committed result over `ctx.Done()`),
  signs accepted batch checkpoints before releasing `w.mu` (parallelizing multi-log signing while
  holding `w.mu`), and serves `Current` under `RLock` (signing cache misses under `RLock` so
  concurrent `Current` calls sign in parallel while `Advance` cannot supersede a head before
  signing finishes) with same-millisecond checkpoint coalescing invalidated immediately on
  `Advance` (so millisecond-freshness checks after a restore reset never see a stale timestamp).
- `RestoreWitness` validates the marker before touching the database in one transaction, never
  lowers the marker (`max(counter, marker) + 1` to both) and stamps `restored_ms` when heads
  may have been lost, keeping the highest `restored_ms` in the marker too so a second restore
  on a lagging clock never moves it back. `InitializeRestoredWitness` initializes a replacement
  witness with a non-zero `restored_ms` for key rotation alongside a capsule restore.
  `Checkpoint.RestoredMS` is signed and omitted when 0, so an unrestored witness signs the
  bytes it always did.
  `SignCheckpoint` is the witness's signature; outside the witness only conformance fixtures
  (`pkg/vaultclient/vaulttest`) call it.
- Accept only age `mlkem768x25519` hybrid recipients (`ValidRecipient`). Post-quantum marketing
  claims rest on it (`docs/superpowers/specs/2026-11-28-kydrive-pq-status.md`).
- `WitnessGetter` (`witnessclient.go`) is the one witness reader for server-side callers (the
  notice tool and the self-check): `GET /v1/logs/{log}`, TLS 1.3, optional SPKI pins
  (`ErrWitnessPin`), no redirects, a caller-set timeout, `ErrMissing` on 404. It returns the
  checkpoint unverified; callers verify it with the witness key. A 404 is unsigned: never treat
  it as proof that a log does not exist.
- Browser WebAssembly and Android build the wire verification code without the SQLite witness
  (`witness.go`), which is for servers and desktops. CI checks that the Android build holds no SQLite.

- Sign document revisions and room bindings under separate domains. The signed scope includes
  tenant, vault, file, signer and witnessed head. Wrap the editor capability separately for
  each member. Readers receive the CryptPad view capability. Optional sorted blob IDs
  reserve encrypted CryptPad files to the signed binding.
- `MaxDocumentBytes` bounds in-memory documents: single-request versions and editor
  checkpoints. A signed revision may be larger, up to the protocol bound `MaxRevisionBytes`.
  The server's file size limit applies on top of that.
- Deletion statements (`vault.Deletion`) sign trash, restore and purge under their own domain
  with a single-use nonce. A purge of revision 0 covers the whole file.
- A `vault.Deletion` with a `kind` is a tree statement (S2): it also signs `create` and
  `move` with a parent, sealed name and tag, and chains by `sequence` and `previous`
  (`Hash`). Its tree fields are `omitempty`, so S1 statements keep their signed bytes.
- `After` in a tree statement and in a `Revision` is the hash of the feed head it was signed for
  (`FeedEntry.After`): the entry is valid directly after that head and nowhere else, so a refused one
  can never be added later. Entries from before it was signed name none and keep their bytes.

- The feed log (`feed.go`): one witness log per restart epoch, anchored by
  `FeedAnchor(membership log, epoch)`; an entry's `Record` is SHA-256 of its JSON without the
  cursor; a `FeedRestart` (its own domain, `File` is the vault) is link 2 of the epoch it
  names, later than From's, and must acknowledge a loss (`Restarts`: `Lost` past `From` or an
  epoch skipped).
  A v2 restart (`kydrive-vault-feed-restart-v2`) carries `Notice`, a `RestoreNotice` digest or
  `NoNotice`; a restart without `Notice` keeps v1's domain and bytes. `WithinCaps` is the
  64-per-restart and 256-per-vault epoch limit (`MaxFeedEpochSkip`, `MaxFeedEpochs`).
  The golden vectors in `feed_test.go` and `notice_test.go` are a wire contract: change them
  only with a protocol version.
- Restore notices (`notice.go`, domain `kydrive-restore-notice-v1`): the operator's offline
  key signs a notice naming deployment, org, vault, `From`, `Lost`, `Epoch`, the feed witness
  checkpoint `Lost` was read from and `expires_ms` (at most 7 days after it). Trust (deployment,
  at most two keys) comes from the verifier's configuration. `VerifyRestoreNotice` is the
  acceptance check for devices and KyDrive: issued (`VerifyIssued`, with the embedded
  checkpoint checked by `VerifyHistoricalCheckpoint`, no age), exact equality with the restart
  (`Binds`), and a fresh checkpoint naming `Lost` with the same `restored_ms`, issued no
  earlier than the embedded one and before expiry, with the verification time before expiry too
  (`VerifyFresh`). Use
  `VerifyHistoricalCheckpoint` only for records of the past; currency needs `VerifyCheckpoint`.
- Recovery records (`recovery.go`) chain per account. Each is signed under separate domains by
  its account key and recovery key, and after registration by the previous recovery key. A
  `rekey` membership record changes only its target's pin and rotates the generation.
- `Replay` carries at most 256 records in 1 MiB of signed JSON. Optional `membership`
  carries the checkpoint's terminal record. Optional `recovery` maps each replayed rekey's
  sequence to its public recovery records from the old pin through the replacement pin.
  Optional `confirm_head` names the exact head a manager confirms after a lossy witness restore.

## Verification
Run `go test -race ./internal/vault` and `go test -race ./internal/api -run TestVault`.
