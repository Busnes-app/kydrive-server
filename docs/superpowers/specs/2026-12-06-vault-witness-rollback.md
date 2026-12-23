# Vault witness rollback safety

Status: built in #280 (6 Dec 2026; owner approved fixing this in the design, not by a manual
restore note). Revised after the independent security reviews of #280 (rounds 2–3): the
coordinated restore fails closed, the marker never goes down, and the reviews' other findings
are fixed or listed below. Historical citations marked `d753268` or `6da7af4` refer to earlier
commits; current code is cited by symbol name.

## The gap

`docs/VAULT-INTEGRATION.md` ("Start a fixture", at `d753268`): "Starting with an older witness
database and the same signing key can let a device with no newer checkpoint accept an old head.
Witness state rollback detection and coordinated restore are release gates." The assurance case
said the same (`docs/ASSURANCE-CASE.md` at `d753268`).

What the code did:

- The witness keeps one row per log, `(log, sequence, hash)`, in SQLite. It only moves a head
  forward (`Witness.Advance` in `internal/vault/witness.go`) and signs the head it holds with
  the current time (`Witness.Current`). Nothing recorded how far the database had got, so a
  copy restored from a backup opened and served.
- A checkpoint is `{head, issued_ms}` signed by the witness key, accepted while under five
  minutes old (`VerifyCheckpoint` in `internal/vault/checkpoint.go`). A restored witness signs
  its old heads with fresh times, so those checkpoints verify.
- A client verified the history the server handed it and accepted any fresh checkpoint naming
  its head (`Session.OpenHistory` in `pkg/vaultclient/shared.go`). It kept nothing between
  sessions, though the vault design asked for a stored head
  (`docs/superpowers/specs/2026-11-22-e2e-vault-design.md`, "What a client refuses" and "What
  a client does with it").
- KyDrive checks every write against its own committed head and wants a fresh checkpoint of
  exactly that head (`Store.CheckVaultAccess` in `internal/drive/vault.go`,
  `vaultDocumentSigner` in `internal/drive/vault_documents.go`). After a capsule restore, a
  replay installed records only up to the witness's head, and an empty replay cleared the
  restore mark when the staged tip was the witness's head (`Store.ReplayVault` in
  `internal/drive/replay.go` at `d753268`). That rule trusts the witness to hold the newest
  head.

So a witness rolled back to an older head, plus a KyDrive serving the matching old log, let any
device open the old head: a removed member back in, the old vault key generation, older content
current.

## Threats

| # | Who | In scope? | After this change |
|---|---|---|---|
| T1 | Honest operator restores the witness database from a backup (15-minute SQLite backups on the test cell) | Yes | Refused at startup until acknowledged with `-restore`. KyDrive is intact, so devices forward the lost receipts and the witness catches up. No device accepts an old head. Tested: `TestWitnessRefusesRollback`, `TestPinAcceptsHonestWitnessRestore`. |
| T2 | Malicious witness operator, KyDrive honest | Yes | Denial of service only: an honest KyDrive serves the full log and refuses any checkpoint not naming its head (`Store.CheckVaultAccess` in `internal/drive/vault.go`); the witness has no records and cannot sign a fork that verifies. The marker does not bind this operator, who controls the file. |
| T3 | Malicious KyDrive, witness honest and intact | Yes | KyDrive can withhold records; the witness names the newer head and the open fails. A device with a pin refuses the old log before it asks the witness. |
| T4 | Malicious KyDrive and malicious (or rolled-back) witness together | Partly | A device that opened a newer head refuses the old one (pin, and a `Session`'s own floor). **Every member device that did not open the vault after the newest change it would need to know about** (a revocation, a key rotation) accepts the rolled-back head: not only new browsers or reinstalled apps, but any existing device that was offline or did not open that vault in between. Such a device then shows the old members and encrypts new files to the old generation, which the removed member can read. Only gossip between devices (not built) closes this. |
| T5 | Honest coordinated restore: KyDrive capsule restore and witness restore in one incident | Yes | The witness refuses to start on the older database; `-restore` stamps its checkpoints as lossy (`restored_ms`). KyDrive no longer reopens a restored vault at a stamped witness head: replays stage, and only a manager's explicit confirmation installs a head, which may be past the witness's. Tested: `TestVaultReplayAfterCoordinatedRestore`. |

The web vault's code comes from KyDrive's origin, so its pin guards against T1, T5 and a
rolled-back witness, not against T3 or T4. The separate-origin browser vault
(`deploy/vault-browser/vault.mjs`) and the native apps can guard against T3 and T4, for heads
they have seen. The native apps (kydrive-desktop) are protected only once they adopt this
`pkg/vaultclient` and store the pin: until then **native pin adoption is an open release gate**.

## Candidate mechanisms

| Mechanism | Stops | Cost | Verdict |
|---|---|---|---|
| **Device head pins**: each device keeps the newest head it verified per vault and refuses a shorter or forked history | T1, T3, T4 and T5 for every device that saw the newer head | Small, client-only; already in the vault design | **Built** (`pkg/vaultclient`, the WebAssembly, the web vault, `vault.mjs`) |
| **Monotonic marker outside the database** | T1 (silent restore of a backup); a database copied back by mistake | Small, witness-only; one fsync and rename per head change | **Built** (`internal/vault`, `cmd/vault-witness`) |
| **Witness restore stamp** (an epoch as a time) in every checkpoint | T5: tells KyDrive the witness may have lost heads since a vault's capsule state, so its head cannot clear a restore | Changes the signed checkpoint bytes only after a lossy restore (`restored_ms` is omitted when 0) | **Built** (round 2, replacing the rejected epoch, see below) |
| Re-anchor with a new witness key on restore | A stolen backup that includes the witness key | Every device must learn the new key through a channel KyDrive does not control | **Only when the key may be compromised.** Part of procedure B. |
| Client gossip of heads between a member's devices or between members | T4 for devices that never saw the newer head | A channel KyDrive does not control, or signed head statements relayed and cross-checked; design work | **Not built.** The fix for T4's residual. |
| KyDrive publishes the witness's latest checkpoint | Nothing: KyDrive is the party T3 and T4 distrust | None | **Rejected.** |

**Why a stamp now (the epoch, reconsidered).** Round 1 rejected an epoch because devices already
compare sequence and hash. The review showed what that missed: KyDrive's replay rule, not the
devices, trusted the witness's head (`Store.ReplayVault` in `internal/drive/replay.go` at
`6da7af4`). After a coordinated restore both servers forgot the same record, the witness's fresh
checkpoint named the old head, and any member at that head, including the removed one, cleared
the mark with an empty replay. Nothing on either server can tell which records were lost; only
the witness knows that it lost some. The stamp carries exactly that, signed:

- `-restore` sets `restored_ms` (the restore's time, never lower than an earlier one in either
  the database or the marker) when heads may have been lost: the database is behind the marker,
  the database restore stamp is behind the marker, or it has a counter and there is no marker
  (`RestoreWitness`, `internal/vault/witness.go`). The one-time upgrade (no counter, no marker)
  and a restore of a current copy stamp nothing. `-initialize -restored`
  (`InitializeRestoredWitness`) sets a non-zero `restored_ms` on a fresh replacement witness so
  key rotation alongside a capsule restore fails closed too.
- Every later checkpoint carries it (`Checkpoint.RestoredMS` in `internal/vault/checkpoint.go`;
  signed in `Checkpoint.message`). The marker also records the highest `restored_ms`, so
  restoring a pre-first-restore backup on a lagging clock can never move `restored_ms` back to
  a value devices or KyDrive saw before.
- KyDrive keeps, per vault, the newest stamp a verified checkpoint carried while the vault was
  not restored (`drive_vaults.witness_restored`, schema 48, `vaultWitnessRestoredSchema` in
  `internal/drive/replay.go`; `noteWitnessRestore`, called from `Store.CheckVaultAccess` in
  `internal/drive/vault.go` and `vaultDocumentSigner` in `internal/drive/vault_documents.go`). A
  capsule restore brings back the capsule's value, so a witness restored after the capsule shows
  as newer: `lost := cp.RestoredMS > witnessRestored` in `Store.ReplayVault`
  (`internal/drive/replay.go`).

Compatibility: a witness never restored signs the same bytes as before. After a lossy restore,
clients built on an older `pkg/vaultclient` cannot verify the stamped checkpoints and fail
closed until they update.

## Recommendation (built)

Device head pins are the security mechanism. The marker turns the failure an honest operator is
likely to cause, starting a witness on a backup, into an explicit, logged step. The restore stamp
keeps KyDrive's replay from trusting a witness that lost heads.

### Device head pins (`pkg/vaultclient`)

- `HistoryInput.Pin *vault.Head`: the newest head this device verified. The verified history
  must contain it (same log; the record at `Pin.Sequence` hashes to `Pin.Hash`), else
  `VerifyHistory`, `OpenHistory` and `ConfirmReplay` refuse "The vault log is older than one this
  device has seen" (`Session.verifyHistory` in `pkg/vaultclient/shared.go`).
- Omitting the pin is explicit: a nil `Pin` needs `FirstOpen: true` (`Session.verifyHistory`),
  so a client that forgets to store and pass it fails instead of silently skipping the check.
- A `Session` keeps its own floor per vault (`Session.floor`, recorded in
  `Session.OpenHistory`), the head it last opened, and refuses a lower one even when the caller
  passes no pin.
- `Session.Head()` returns the open vault's head for the caller to store.
- The WebAssembly decodes `HistoryInput` from JSON, so `Pin` and `FirstOpen` pass through
  (tested through the real bridge in `cmd/vault-browser/main_js_test.go`).
- The web vault (`headPin` and `VaultSession.open` in `web/src/vault/client.ts`, key
  `kydrive-vault-head:<user>:<vault>`) and the separate-origin browser vault (`headKey`,
  `headPin` and `openVault` in `deploy/vault-browser/vault.mjs`, key
  `kydrive-vault-browser:<drive>:head:<user>:<vault>`) keep one key per vault, so tabs opening
  different vaults never overwrite each other. Each reads the pin again right before
  `openVault`, with no await between that read, the WebAssembly's check and the save, and never
  saves a lower head: a tab that read an older pin while another tab opened a newer head is
  refused, not downgraded. Damaged stored pins fail closed instead of reading as a first open.

### Witness marker (`internal/vault`, `cmd/vault-witness`)

- The database holds `witness_counter(id=1, value, restored_ms)`. Each head change adds one in
  the same transaction; after the commit and before the checkpoint is returned, the witness
  writes the value to the marker (temporary file, fsync, rename, directory fsync). If that write
  fails the request answers 503, and every later answer naming a head first raises the marker
  to the database's counter, or fails too.
- `-marker-file` is required and must be outside `-state-dir`. Its directory must be owner-only
  and not a symbolic link, the marker a regular file (`lockMarker` and `readMarker` in
  `internal/vault/witness.go`). The witness holds an exclusive lock on the directory while it
  runs, so a second process (serving, `-restore` or `-initialize`) is refused.
- **Failure domain.** A marker on the same volume or disk as the state is taken back by a VM,
  disk or volume snapshot restore together with the database, and then cannot detect it: only
  device pins and the T5 rules remain. The marker must live on a separate persistent volume or
  disk that state snapshots and backups exclude (in a container: a second volume, never the
  container's layer). The witness logs a warning at startup when the two share a filesystem
  (`vault.SameFilesystem` check in `run`, `cmd/vault-witness/main.go`).
- At startup the witness refuses a database behind the marker ("N head changes older than its
  marker"), a database whose restore stamp is behind the marker, a missing or malformed marker,
  and a database with no counter; `-initialize` refuses an existing marker. A database ahead of
  the marker (a crash between commit and marker write, or upgrading a legacy single-field
  marker) raises it.
- `-restore` validates the marker first and updates `witness_counter` in one transaction: counter
  and marker both become `max(counter, marker) + 1`, and the marker stores the highest
  `restored_ms` too, so neither the counter nor the restore stamp ever goes down and a backup
  older than heads signed before the restore is still refused; it reports the loss and stamps
  checkpoints when heads may have been lost. `-initialize -restored` initializes a replacement
  witness with a non-zero `restored_ms` in both the database and the marker.

### KyDrive

- Schema 48 adds `drive_vaults.witness_restored`.
- `Store.ReplayVault` (`internal/drive/replay.go`): with an unstamped checkpoint (or one the
  vault's state already recorded) the rule is unchanged: batches end at most at the witness's
  head and the one ending at it installs. With a newer stamp (`lost`), only a manager (at the
  batch end, or at `Membership` when staging at or below the witness's head) may stage records
  at all (403 otherwise); the mark clears only on `Replay.ConfirmHead` naming the exact head
  (log, sequence and hash) to install from a manager in that head's state (403 otherwise), and
  the installed log must contain the witness's head, so the witness can advance to it from
  KyDrive's receipts. With records, the staged end must equal `ConfirmHead`; with an empty
  batch, `ConfirmHead` must match the vault's log and lie between `current.Sequence` and `tip`,
  match the record's hash, and staged records above `ConfirmHead` are discarded.
- Native devices build that replay with `Session.ConfirmReplay(history, serverHead)`
  (`pkg/vaultclient/replay.go`): it verifies the device's own records against its pin, checks
  the stamped checkpoint names one of their heads, includes `ConfirmHead` before checking
  `vault.MaxReplayBytes` (splitting a single final record that exceeds the limit with
  `ConfirmHead` into a staging batch followed by an empty confirming batch), and requires the
  caller to be a manager for every batch (refusing early when a manager added or promoted only
  in a later batch cannot stage an earlier one). After the install,
  `GET /api/vaults/{id}/records` serves the receipts again and any device forwards them, which
  ends the round-1 deadlock (the witness only advances on publisher receipts, which KyDrive had
  lost with the records).

### Why an honest witness-only restore loses nothing

The witness accepts a head only from receipts KyDrive's publisher key signed after KyDrive
committed the record. With KyDrive intact, every head the witness lost is still in KyDrive with
its receipts, and any device that opens the vault forwards them. Until then KyDrive refuses
writes to the affected vaults (the checkpoint names an older head than its own), and the web
vault reopens the vault on a 409 (`VaultSession.reopen` and `VaultSession.change` in
`web/src/vault/client.ts`; an upload reopens and seals again under the current generation in
`VaultSession.upload`), which forwards the receipts.

## Restore procedure

Keep apart: the witness signing key (offline escrow), the witness database backups, and the
marker (on its own volume, outside the state directory and every backup). Run every step as the
witness's own account.

**A. The witness database is lost or damaged; the host and its marker survive.**

1. Stop the witness. Leave the marker file alone.
2. Delete any `witness.db-journal`, `witness.db-wal` or `witness.db-shm` left in the state
   directory: they belong to the lost database and SQLite would apply them to the backup.
3. Put the newest database backup at `<state-dir>/witness.db`, owner-only.
4. Start the witness as normal. It refuses and says how many head changes the backup lacks.
5. Do not restore KyDrive. Run `vault-witness -restore` with the serving flags. It prints the
   loss, moves the marker past it, stamps checkpoints, and exits.
6. Start the witness. Vaults whose head moved in the lost window refuse writes until a member's
   device opens them and forwards the receipts; every device that saw a lost head refuses an
   older one.

**B. The witness host is lost (marker gone).** Verify clock synchronization (NTP) on the
replacement host first. Build the new host as in the runbook, with the same key, the newest
backup and a new, empty owner-only marker directory on its own volume. Start: it refuses (no
marker). Run `-restore` (which stamps checkpoints: the loss is unknown), then serve, as in A.
If the witness key may have left the host's control, rotate instead: generate a new key,
`-initialize` a new database with a **new `-marker-file` path** in a new empty directory
(`-initialize` refuses an existing marker) — and **pass `-restored` (`-initialize -restored`)
when KyDrive is also being restored from a capsule (C)** so the replacement witness carries a
non-zero `restored_ms` from the start — set `KYDRIVE_VAULT_WITNESS_KEY` and ship the key to
native apps through their signed configuration. Devices re-forward receipts from genesis, and
pins still decide.

**C. KyDrive is also being restored (capsule restore).** Do A or B first (with `-initialize
-restored` if B rotated the witness key) and leave the witness running. Then restore KyDrive
(`docs/RESTORE.md`); every vault is marked restored. A vault whose capsule state predates the
witness's stamp reopens only when a manager confirms: the manager's native device replays the
records it holds past the restored head and confirms (`Session.ConfirmReplay`, setting
`ConfirmHead`), or confirms the restored head if it holds nothing newer (discarding any staged
records above it). KyDrive then serves the receipts and devices forward them to the witness. A
vault no manager confirms stays read-only. A member who saw a lost head refuses an older log
(pin).

**Never:** copy an older database over a running witness; delete or edit the marker to make the
witness start; run `-initialize` to replace a database; back up or snapshot the marker with the
database.

## Residual risks

- T4 for every device that did not open the vault after the change it would need (above).
- In T5, a manager removed in the window both copies lost is still a manager at the restored
  head and can confirm it (or stage and confirm a fork). Devices that saw the removal refuse
  that log; devices that did not are T4's residual.
- A whole-disk or VM snapshot restore that includes the marker defeats the marker (above); the
  startup warning catches only a shared filesystem, not a snapshot policy.

## Recovery keys and device linking

- A device that links (PKCE approval) or recovers its account starts with no pins and opens
  with `FirstOpen`. Until it has opened a vault it is in T4's residual for that vault. Pins are
  per device and not synchronised through KyDrive, which could roll them back with everything
  else.
- The vault invitation passes through a trusted channel (`docs/VAULT-INTEGRATION.md`). A client
  may also pass the inviter's current head there and use it as the new member's first pin;
  `HistoryInput.Pin` takes it as is. Not built in the web vaults.
- A rekey (recovery-key replacement) is a record like any other and is covered by the pin.

## Tree and file rollback: the feed log

Status: built 15 Dec 2026 (ky-launch#12 lane 4, the last hosted-Drive release gate). Revised
after council round 1: one witness log per restart epoch instead of a chain continued from the
lost head, a confirmed-tree gate and a Session floor, manager-pin evidence for a coordinated
restore, golden vectors, and the migration baseline. Revised after council round 2: a restart
names its epoch, so a second restore from a backup older than an earlier restart can skip the
epochs the witness already holds; the web vault offers a manager the restored copy in every
case `SignFeedRestart` supports and passes on errors that are not rollbacks; the schema 52 fill
works in bounded batches; the tests separate a dropped manifest from a dropped statement and
restore a consistent snapshot. Revised after the security review: skipped epochs are forwarded
and witnessed, and a server-side fence keeps feed writes out until recovery completes. Revised
after council round 3 (the last): the web vault replays an
unchanged membership itself before a restart, says when it cannot or when every epoch it may
skip to is taken, completes a coordinated-restore acceptance in its tests, and the schema 52
fill is tested through the production upgrade from schema 51.

### What the gate requires

Before this change, the witness and pins covered only `vault.Head`, the membership log. Evidence
from that code:

- The encrypted tree is a signed chain with its own head (`vault.TreeHead`,
  `internal/vault/document.go`). `Session.VerifyFeed` (`pkg/vaultclient/tree.go`) checks each
  statement against the one before, and each file's versions as contiguous numbers, but only
  from where the feed it is given starts. It kept nothing between sessions and asked no witness.
- Version manifests are not in the tree chain at all. A feed entry is a statement or a manifest
  (`vault.FeedEntry`), and a manifest is checked only for its number being one past the file's
  last (`Revision.Number != t.latest[r.File]+1`). A feed that leaves out a file's newest
  versions still verifies, and the file shows an older version as current.
- The web vault reloads the whole feed from cursor 0 on every open (`loadTree` in
  `web/src/vault/client.ts`). It pinned the membership head (`headName`) but no feed position.
- `GET /api/vaults/{id}/feed` serves the feed as `drive_vault_feed` holds it
  (`Store.VaultFeed`, `internal/drive/vault_tree.go`), and the feed is never pruned. A capsule
  restore (`UPDATE drive_vaults SET restored=?` in `internal/store/sqlstore.go`) takes the feed
  back to the snapshot under the same publisher key. Nothing stopped the restored server serving
  that shorter feed as current, and no device noticed.
- `openBegin` (`cmd/vault-browser/main_js.go`) already refuses a downloaded manifest that
  differs from the one the verified tree holds for that number, so the server cannot swap the
  bytes of a version the tree names. The gap is a feed that stops early.

So the requirement is: **a client refuses a feed (tree statements and version manifests
together) that is older than one it verified, or older than one the witness attested, including
after KyDrive's database is restored under the same publisher key. A legitimate restore
reopens only when a manager acknowledges what was lost.**

### What is pinned, and where

- **The feed log** (`internal/vault/feed.go`). Every feed entry, a statement, a manifest or a
  restart, is a `vault.Link` in a hash chain, the membership log's link format. The chain is cut
  into **epochs**: epoch 0 starts with the vault, and each restart (below) starts the next.
  Each epoch is its own witness log. Its link 1 is a fixed anchor,
  `Link{Sequence: 1, Record: SHA-256("kydrive-vault-feed-v1" NUL <membership log ID> NUL <epoch>)}`,
  and its hash is the log's ID (`vault.FeedLog`). A device therefore knows every log ID from
  the verified membership log before it reads an entry, and an empty feed is still a log. An
  entry adds `Link{prev.Sequence+1, prev.Hash, Record}`, where `Record`
  (`FeedEntry.Record`) is SHA-256 of the entry's JSON, signatures included, without the
  server's cursor; a restart is link 2 of the epoch it names (`vault.FeedLink`). The encoding is
  Go's `encoding/json` of the protocol structs, fixed for other implementations by the golden
  vectors in `internal/vault/feed_test.go` (the anchors checked against an independent
  computation). A feed head is a `vault.Head{Log, Sequence, Hash}`.
- **The witness.** KyDrive signs a publisher receipt for any link of any epoch on request
  (`GET /api/vaults/{id}/feed/receipts?epoch=<e>&after=<sequence>`, at most 32, the anchor
  first), and devices forward them to the witness through the existing `/api/vault-witness/{log}`
  proxy, as for membership records. The witness is unchanged: it keeps any log whose ID is the
  hash of its link 1, and moves a head only forward. KyDrive stores each feed row's epoch and
  link position (`epoch`, `link_sequence`, `link_previous`, schema 52) and computes the head
  from the last row, so it signs receipts without rehashing the feed.
- **The device.** Each device keeps the newest feed head it confirmed per vault (the web vault's
  `kydrive-vault-feed:<user>:<vault>`), next to the membership pin. It is read again right before
  the check, with no await between the read, the check and the save. A `Session` also keeps its
  own floor per vault (the head `CheckFeed` last accepted) and refuses a feed that does not hold
  it, pin or not.

Because every epoch is a separate log that starts at a fixed anchor, a witness that is restored
or replaced is brought back by forwarding KyDrive's receipts for each epoch; nothing has to
be replayed across a restart's gap. Devices forward and check every epoch up to the current
one, skipped epochs included (only their anchors exist), so a rebuilt witness still knows every
epoch a restart passed, and a feed served without that restart fails `NextUnknown`. This costs
about three witness requests per epoch on each check. Epochs grow only through manager-signed
restarts (a server cannot add one, nor skip epochs, without a manager's signature), at most 64
per restart, and restarts follow restores, which are rare. So the walk is not cached; a cache
of confirmed epochs is a possible later optimization.

### How a rollback is detected

After a device has read the whole feed (`VerifyFeed`), `Session.CheckFeed` accepts it only if:

1. the feed holds the device's pin and the Session's floor: the link at the pin's log and
   sequence has the pin's hash, or the pin lies in a closed epoch between that epoch's restart
   `From` and `Lost` (acknowledged lost), or is `Lost` itself. A nil pin needs `FirstOpen`;
2. each earlier epoch's witness head is one the feed holds or a restart acknowledged lost (any
   head of a skipped epoch);
3. the current epoch's witness checkpoint names exactly the head the device computed. The device
   forwards the receipts the witness lacks first. A checkpoint ahead is `ErrFeedBehind`: the web
   vault reads the feed again, twice at most (another device may just have written), and then
   refuses; and
4. the witness answers that it has no log for the next epoch (`NextUnknown`), so the server has
   not left out a restart.

Every checkpoint is verified with the witness key from `/api/vault/config` in the WebAssembly,
as membership checkpoints are. The device stores the head only after the check passes.
`VerifyFeed` marks the tree unconfirmed whenever it applies an entry, and `CheckFeed` marks it
confirmed (`Tree.Confirmed`); the WebAssembly lists nothing from, signs nothing on and opens no
version through a tree that is not confirmed. This covers incremental syncs after a write too.

A served older tree and a served older version are the same case: the feed stops before the
newest statement or manifest, so its head is below the pin and the witness's head. A fresh
device with no pin opens with `FirstOpen`, and the witness check still refuses a feed behind
the witness. With the witness intact, every device detects a restored KyDrive.

Witness unavailable is an error, not a rollback: the open fails as it already did when the
membership checkpoint was unavailable.

### What the user sees

- A refused feed: "This workspace's files are older than this device or the witness has seen.
  The server may have been restored from a backup or changed. Do not add files; tell your
  administrator." The workspace does not open (heading "These files are older than before").
- A manager sees the same and **Accept the restored copy** when a restart can be signed: the
  witness holds newer files of the current epoch, the witness knows a later epoch the feed
  lacks, or the witness says it was itself restored with loss and this browser saw newer files. It asks for confirmation ("Only do this if your administrator
  told you the drive was restored from a backup…") and then posts a restart.
- After a restart, every device whose pin the restart covers opens without a prompt.

### How a legitimate restore is handled

A capsule restore leaves KyDrive's feed at head `M` of epoch `k` while the witness holds `N > M`
of the same log. No device holds the lost entries' ciphertext for most files, so the entries are
not replayed. A manager acknowledges them instead:

- A **feed restart** (`vault.FeedRestart`) is a manager-signed statement under its own domain,
  `kydrive-vault-feed-restart-v1`. It carries the vault's org, the membership head and generation
  it was signed at (as every vault statement does; `File` is the vault's own ID), `From`, the
  feed head the manager's device verified (`M`), `Lost`, the newest head of that epoch known
  lost (`N`, in the same log, at or past `From`), and `Epoch`, the epoch it starts.
- It is the first entry of epoch `Epoch`, link 2 after that epoch's anchor. `Epoch` is normally
  `k+1`. When the backup predates an earlier restart, the witness already holds later epochs, and
  the manager's device picks the first epoch the witness does not know (at most 64 ahead). The
  epochs in between are acknowledged lost whole, and a pin in one of them is covered. A restart
  must acknowledge a loss: `Lost` past `From`, or at least one skipped epoch
  (`FeedRestart.Restarts`). The old epoch stays as it is: its witness log keeps `N`, and every
  device sees in the restart which entries were lost and that a manager said so.
- KyDrive accepts it (`POST /api/vaults/{id}/feed/restart`) only from a manager at the exact
  current membership head under a fresh membership checkpoint. That needs a writable vault, so a
  restored vault's membership replay comes first. The web vault does that replay itself when the
  membership did not change since the backup: an empty replay at the witness's head, which
  KyDrive's replay rules accept only then. When members changed after the backup, a device that
  holds those records must replay them (`Session.ConfirmReplay`, native clients), and the web
  vault says so instead of posting a restart. `From` must equal KyDrive's feed head and
  the restart must start a later epoch with a loss, as devices check. A
  fresh witness checkpoint of epoch `k`'s log must name exactly `Lost`, or, when the witness says
  it was itself restored with loss (`restored_ms`), a head before `Lost`. These checks keep a
  mistaken restart out; the devices' checks are what protect.
- A device verifying the feed checks the restart's signature, that the signer was a manager at
  the membership head it cites, that `From` is the head it computed, and that it starts a later
  epoch with a loss. `SignFeedRestart`
  signs only when the witness (or, below, the manager's pin) is past the head.

A restored KyDrive whose feed the witness never saw past (nothing changed since the snapshot)
needs no restart: the witness's head is on the feed.

**The server's feed fence.** The restore reset sets `drive_vaults.feed_restored` (schema 52)
with `restored`. While it is set, KyDrive refuses every tree statement and version (409, "Vault
files restored from a backup") even after the membership replay lifts `restored`. Without the
fence, writes on the restored branch could pass the witness's sequence on a branch the witness
refuses, and the restart rules could then no longer express the loss. The upload preflight and
the tree route check the fence first, so no ciphertext is sealed and stored for a refused write.
Two things clear it:

- a manager's restart; or
- `POST /api/vaults/{id}/feed/confirm` from a **manager's** device. It carries a fresh witness
  checkpoint, issued after the reset, naming exactly the restored feed's head, from a witness not
  restored with loss since the vault's state (`restored_ms` no newer than `witness_restored`, as
  the membership replay requires). That is the case where nothing the witness saw was lost and no
  restart is needed. It is manager-only because the server cannot see whether the witness knows a
  later epoch; the manager's device checks that (`NextUnknown`) before confirming.

`GET .../feed` reports both marks (`restored` for the feed, `membership_restored`). After its own
check passes, a manager's web vault finishes a lossless restore by itself: an empty membership
replay at the witness's head (refused when members changed after the backup, or answered as only
staged), then the confirm. A non-manager's web vault changes nothing and shows that the workspace
is read-only until a manager opens it, or, on a multi-tenant server (`closed`), that it stays
closed until then: there KyDrive gives out no content of a restored vault, since its list of
members may be older than a removal (`vaultReadable`).

### Coordinated restore and residuals

- KyDrive intact, witness restored or replaced: devices forward KyDrive's receipts for every
  epoch and the witness catches up. A witness restored to a head inside an acknowledged loss is
  accepted, since the restart covers it. Nothing is lost.
- Both restored, the witness behind KyDrive: forwarding brings the witness to KyDrive's head, so
  every device without a pin past it opens with no restart. A device that saw a later head
  refuses. If a manager's own device saw that later head, the manager can restart with `Lost`
  set to the manager's pin, because the witness's checkpoint carries a non-zero `restored_ms`
  (it admits it may have lost heads). That restart covers every device pinned at or below it.
  A device pinned past every manager's pin still refuses. Its user opens the vault from a fresh
  browser profile or device, which accepts the current feed as a first open.
- A server that leaves out a restart from a feed is refused while the witness knows the next
  epoch's log (`NextUnknown`). If both servers lost it, the T4 residual applies.
- T4 is unchanged: a malicious KyDrive and a malicious or rolled-back witness together fool a
  device that never saw the newer head.
- The web vault's code comes from KyDrive's origin, and KyDrive proxies the witness for it. In
  the browser this protects against an honest restore and a rolled-back witness, not against a
  malicious KyDrive (as for membership). Native clients that reach the witness directly over TLS
  also get the `NextUnknown` answer authenticated.
- A manager can be talked into accepting a restart. The prompt says to accept only after an
  administrator restored the drive.
- **Backups.** A backup from before an earlier restart needs a restart that skips the epochs the
  witness holds, which the web vault offers, up to 64 epochs ahead of the backup's. A backup more
  than 63 restarts older than the witness's newest epoch cannot be accepted; the web vault says
  so, and the operator restores a newer backup instead. Restore the witness from
  its own backups as the witness runbook says; it never needs KyDrive's backups.
- **Baseline.** Existing vaults gain their feed log at schema 52 (`fillVaultFeedLinks` computes
  epoch-0 links for every row, 500 rows of one vault at a time; there were no restarts). Nothing attests what devices saw before
  the upgrade. The guarantee starts at each vault's first witnessed feed head after the upgrade:
  the first open by any member forwards the receipts, and each device's first open is a
  `FirstOpen`. Deploy the server and the web bundle together.

### Native clients (kydrive-desktop, KyDrive for Android)

Not built here; they are the separate launch item (lane 4, phase 2). Each needs to:

- store the feed pin per vault in keystore-backed storage, next to the membership pin;
- after `VerifyFeed`, for every epoch in `FeedLogs` but the last, fetch and forward receipts and
  get the witness's checkpoint, and ask about the last log (404 is `NextUnknown`);
- call `Session.CheckFeed` with the pin (or `FirstOpen`) before showing the tree, and show and
  sign nothing while `Tree.Confirmed` is false;
- store the returned head, refuse with the message above (`ErrFeedRolledBack`; retry on
  `ErrFeedBehind`; other errors are not rollbacks), and offer managers `Session.SignFeedRestart`
  (passing the manager's own pin and the first epoch the witness does not know, found with
  `Session.FeedLog`) behind a confirmation.

Until then they are not protected.

### Tests

- `internal/vault`: golden vectors for both anchors, every entry kind's record and full link
  hashes, all computed independently in Python, and the cursor's exclusion
  (`TestFeedLogVectors`); the restart signature covers every field, epoch included, and its
  shape needs `Lost` at or past `From` in one log (`TestFeedRestartSignature`).
- `pkg/vaultclient` (`feed_test.go`, real witness):
  - `TestCheckFeedRefusesOlderTreeAndVersion`: a feed without only its newest statement, and
    one without only its newest manifest, are each refused by the pin, by the Session's floor
    and, on a fresh device, by the witness. The honest feed opens, an entry read later
    unconfirms the tree, no pin without `FirstOpen` is refused, and a fork at the pin is refused.
  - `TestCheckFeedRestartAfterRestore`: a manager's restart lets pinned and fresh devices open
    the restored feed, and so does a rebuilt witness. Refused: an editor's restart, one with a
    stale `From`, one into the same epoch, one that loses nothing, one short of the witness's
    head, a pin past the head and a feed without its restart.
  - `TestCheckFeedCoordinatedRestore`: after a coordinated restore a manager's restart covers the
    manager's pin, and a feed truncated before a known restart is refused.
  - `TestCheckFeedSecondRestoreAcrossRestart`: a second restore from before an earlier restart is
    refused, a restart into the epoch the witness holds is refused, and one that skips to the
    next unknown epoch reopens pinned and fresh devices. After a witness rebuild the skipped
    epoch is witnessed again and a fresh device served the feed without the second restart is
    refused.
  - `TestFeedRefusalsMatchTheWebVault`: the web vault recognises both refusals.
- `internal/drive`: schema 52 fills each existing row's link as a client computes it, across
  more than one batch (`TestVaultFeedLinkFill`), and through the production upgrade from a
  populated schema 51 (`TestVaultFeedLinksOnSchema52Upgrade`, SQLite). The Postgres upgrade
  tests apply schemas 50 to 52.
- `internal/api` (`TestVaultFeedRollbackAndRestart`, real witness):
  - An empty feed's receipts are its anchor, and forwarded receipts give the head a client computes.
  - A consistent snapshot of every vault table, restored and marked restored as the capsule reset
    does, serves a shorter feed than the witness holds.
  - The restart is refused until the membership replay. After it, an editor's statement is still
    refused by the feed fence, and a checkpoint of the witness's head does not lift it. The route
    refuses an editor, a stale `From` and a `Lost` the witness did not sign, and accepts the
    documented restart, which lifts the fence.
  - The witness then takes the next epoch, and a second restart from the same head is refused.
    The feed goes on from the restored tree: the restored file's next version, and a new folder.
- `internal/api` (`TestVaultFeedConfirmAfterLosslessRestore`): after a lossless restore a
  version is refused at completion until a member confirms with a fresh checkpoint of the feed
  head; a checkpoint from before the reset or of another head is refused.
- WebAssembly (`cmd/vault-browser`): nothing is listed or signed before `treeCheckFeed`, `treeFeed`
  names the epochs, and a feed behind the witness is refused through the JSON bridge.
- Web vault (`vault.test.tsx`, a fake that models epochs):
  - The feed pin is stored after an open and the witness is told.
  - An older feed is refused and the pin kept, and a fresh browser is refused with the manager's
    prompt available.
  - A manager's restart opens epoch 1 and keeps the old epoch's witness head, and another session
    reopens it from its pin.
  - A second restore and a coordinated restore both offer the restored copy, and a second restore
    skips to epoch 2.
  - A coordinated restore's restart covers this browser's pin and reopens from another session.
  - An unchanged membership is replayed before the restart, and a refused replay is explained.
  - With all 64 epochs taken the accept is refused with an explicit message; with the last free,
    the restart goes into it.
  - A check error that is not a rollback is passed on.
  - A fenced feed is confirmed once after the check; a rebuilt witness learns a skipped epoch again.
  - The drive shows the prompt and posts only after confirmation.

## Tests (each fails with its fix reverted)

- `internal/vault`: a database restored from an earlier copy is refused; a missing marker and a
  pre-change database are refused; `-initialize` refuses an existing marker; `-restore` accepts
  the older database and forwarded receipts restore the true head; a database ahead of its
  marker raises it; a failed marker write never answers a head
  (`TestWitnessRefusesRollback`, `TestWitnessMarkerCatchUpAndUpgrade`,
  `TestWitnessMarkerWriteFailure`); the marker never goes down across a restore
  (`TestWitnessRestoreKeepsMarkerMonotonic`); lossy restores stamp signed checkpoints, lossless
  ones and the upgrade do not (`TestWitnessLossyRestoreStampsCheckpoints`,
  `TestWitnessRestoreUpgradeAndLostHost`); `-initialize -restored` (`InitializeRestoredWitness`)
  stamps replacement witnesses from the start (`TestInitializeRestoredWitnessStampsCheckpoints`);
  the marker preserves the highest `restored_ms` across restores even on a lagging clock
  (`TestWitnessRestoreStampNeverMovesBackOnLaggingClock`); `RestoreWitness` validates the marker
  before touching the database in one transaction
  (`TestWitnessRestoreValidatesMarkerBeforeTouchingDatabase`); a malformed or linked marker, a
  readable or linked directory and a second process are refused (`TestWitnessMarkerFileAndLock`);
  `OpenWitness` refuses a restore stamp behind the marker
  (`TestOpenWitnessRefusesRestoreStampBehindMarker`); `RestoreWitness` marks lossy when
  `dbRestoredMS < stored.restoredMS` (`TestRestoreWitnessMarksLossyWhenRestoreStampBehindMarker`);
  malformed two-field/empty markers are refused and a legacy single-field marker upgrades to carry
  `restored_ms` (`TestWitnessMarkerParseErrorsAndLegacyUpgrade`).
- `cmd/vault-witness`: a marker inside the state directory is refused; the shared-filesystem
  warning; the command-line restore flow end to end (`TestWitnessCommandRestore`); `-initialize
  -restored` stamps checkpoints and `-restored` alone is refused
  (`TestWitnessCommandInitializeRestored`); `-restore` prints distinct, accurate log messages for
  missing marker vs. restore-stamp-behind-marker vs. lossless restores
  (`TestWitnessCommandRestoreLogMessages`).
- `pkg/vaultclient`: a pinned device refuses an older history a restored witness signs fresh,
  a fork at the pin and a fork below the head; the `Session` floor refuses an older head without
  a pin; no pin without `FirstOpen` is refused; a new device with `FirstOpen` opens (the T4
  residual, stated as a test); after the receipts are forwarded the pinned device opens the
  true head (`TestPinRefusesRolledBackWitness`, `TestPinAcceptsHonestWitnessRestore`);
  `ConfirmReplay` fails early for late-added, late-promoted and non-manager callers across
  multiple batches and sets `ConfirmHead` on the final batch
  (`TestConfirmReplayRefusesLateAddedManagerMultiBatch`); `ConfirmReplay` accounts for
  `ConfirmHead` before checking `vault.MaxReplayBytes` and splits an oversized single final
  record into a staging batch plus an empty confirming batch
  (`TestConfirmReplayRespectsMaxReplayBytes`).
- `internal/api`: T5 end to end: the removed member's empty replay and confirmation are refused,
  a manager's `ConfirmReplay` installs the removal past the witness's head, the witness catches
  up from KyDrive's receipts, and a later KyDrive-only restore unfreezes as before
  (`TestVaultReplayAfterCoordinatedRestore`); `ConfirmHead` binds the installed head (including
  `ConfirmHead.Log` on empty and non-empty paths), discards staged records above it on an empty
  batch, and blocks non-managers from staging past the restored witness head
  (`TestVaultConfirmHeadBindsTargetAndManagerStages`); when `lost` is true, non-managers cannot
  stage at or below `cp.Head` or delete a manager's staged records
  (`TestVaultLostWitnessNonManagerCannotStageOrDelete`); key rotation with
  `InitializeRestoredWitness` alongside a capsule restore fails closed
  (`TestVaultReplayAfterKeyRotationAndCapsuleRestore`).
- WebAssembly: `Pin` and `FirstOpen` reach the checks through the JSON bridge.
- Web vault and `deploy/vault-browser/vault.mjs`: the pin is stored after an open, passed on
  the next and never lowered by a tab that read an older one (including `vault.mjs` re-reading
  `headPin` right before `localStorage.setItem`, `web/src/vault/vaultBrowser.test.ts`); damaged
  pins fail closed; a 409 reopens the vault and an upload seals again; a rollback error replaces
  the opening status.

## Not built

Gossip; invitation-carried pins in the web vaults; native app adoption (release gate above);
a server-side command that brings a restored
witness current from KyDrive's receipts without a device. Synchronous off-host replication of
the witness database would shrink A's loss window to zero; it is an operator choice.
