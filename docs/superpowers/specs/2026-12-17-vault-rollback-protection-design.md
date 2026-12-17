# Vault rollback protection: launch closure

Status: **Approved** by the owner, 17 Dec 2026 (revision 5, after council rounds 1–4). Not
built yet. The cross-device record (§4) blocks the hosted web launch. The owner's decisions are
in §11.

This design covers the launch item "Drive rollback protection". A server that is malicious,
or restored from a backup, must not silently serve an older encrypted tree or file version to
a client that has already seen a newer one. Most of this is built:

- membership pins and the witness marker (#280, the
  [witness rollback design](2026-12-06-vault-witness-rollback.md));
- the feed log (#301, merged 16 Dec; section "Tree and file rollback: the feed log" of the same
  design).

This document does not redesign that work. It maps the launch item to the built mechanisms
(§2), names what is open (§3), and designs the remaining pieces (§4–§8).

## Changes since approval

- **17 Dec, Security review clarification, matching #310:** cancelled writes stay
  uncommittable permanently. Outcomes and the device's cancelled-heads list could otherwise
  expire after 30 days and let a delayed write with an unchanged base commit.
  - `intent_id` now carries its creation time, and KyDrive commits a write only within 24 hours
    of it, so no write can outlive the 30-day outcome retention.
  - A cancel of an unknown intent older than 30 days answers `expired`.
  - The wire contract is in §4.4. Test: `TestVaultWriteIntentSurvivesPrune`.
- **17 Dec, second Security review clarification:** the device no longer depends on KyDrive
  honouring its window.
  - The device keeps its cancellation evidence for the **vault's lifetime**: the cancelled head
    H and the digest of every entry record the cancelled write carried.
  - It refuses any feed that contains one of those records, at any position.
  - The list is capped at 256 records per vault per device. On overflow the vault closes and
    the manager reseeds it.
  - There is no device-side 24-hour check, because `intent_id` travels in a request header and
    is not part of the signed entries.
  - Tests: `TestVaultWriteIntentSurvivesPrune` (server) and `TestCancelledRecordsOutlivePrune`
    (`pkg/vaultclient`, row 2).

## Changes since r4

| r4 blocker | Change | Verification |
|---|---|---|
| 1 An intent could be cleared before a delayed commit landed | Each write carries an `intent_id`. KyDrive records each intent's outcome (committed with H, or cancelled) in the same transaction as the commit. A device clears an intent only when H is in the witnessed record, or when KyDrive's cancel answer says `cancelled` and the verified feed does not hold H. A feed showing B no longer clears anything. A cancelled intent can never commit. A late commit that a dishonest KyDrive lets through is caught by the cancelled-heads list (§4.4). | `TestVaultWriteIntentDelayedCommit` (§10) |
| 2 Tabs could overwrite each other's intent | Each intent is stored under its own key, `kydrive-vault-intent:<user>:<vault>:<intent_id>`. All intent work runs inside a per-vault Web Lock, `kydrive-vault-write:<user>:<vault>`, which the browser releases when a tab crashes. Without Web Locks the vault is read-only. A tab deletes only its own `intent_id`. Two tabs writing at once are defined in §4.4. | `two tabs write the same vault` (§10) |
| 3 Compacted logs could not verify intermediate floor transitions | Compaction now **refuses while a device could still need the entries**. The rollover link list is removed. KyIdentity deletes a log's sealed entries only when every linked device's record pin is in a later log, or the device has been unlinked. A device whose pin's entries are missing refuses. Every transition a device holds a pin for stays independently verifiable (§4.2). | `TestSeenHeadsCompactionWaitsForPins` and `TestSeenHeadsDropAndRestoreBeforeRollover` (§10) |

## Changes since r3

Revision 4 makes only the r3 fixes. It adds no new mechanism beyond what they require.

| r3 finding | Change |
|---|---|
| 1 The own write had no durable state | Before sending a write, the device stores a **write intent**: the base head, the entry records, and the head H they produce, which is computable in advance. The intent is stored in the same storage as the pins, and it is also the write hold. If that storage fails, the write is not sent. On every open, and before any write, an intent is reconciled against the served feed and the witnessed record. A lost commit response is resolved the same way. A damaged intent closes the vault. *The clearing rule and the single-intent key are superseded by r4 rows 1 and 2.* |
| 2 Rollover deletion broke old pins | A rollover entry now carries its log's full, padded link list. It is the signed bridge. KyIdentity keeps every rollover entry for the account's lifetime and deletes only the middle entries of older logs. A device with an old pin verifies the pin against that list, the chain of rollovers, and its own stored slots. *Superseded by r4 row 3.* |
| 3 The notice did not enforce its loss and checkpoint | The notice adds a unique `restore_id`. Devices and KyDrive require exact equality of deployment, vault, `From`, `Lost` and `Epoch` with the restart. They verify the notice's embedded checkpoint (signature, head = `Lost`), and require its `restored_ms` to equal the fresh checkpoint's. Otherwise they refuse (§5.1). |
| 4 Rotation for a device with only the new key (non-blocking) | The new log's first entry, signed by the new key, names the old public key, and the old key's successor entry is sealed to both recipients, so the binding is mutual (§4.1). |
| 5 The notice clock (non-blocking) | Notice lifetime is at most 7 days, and witness time may not regress. The existing 5-minute device-clock freshness check bounds the witness clock (§5.1). |
| 6 Reseed (non-blocking) | Reseed is a new vault with an explicit loss disclosure, not a recovery. The 32-epoch alert stops further restores (§5.3). |
| 7 The audit trail (non-blocking) | KyDrive reports each restart to the fleet monitor's append-only event log, as an advisory, not an authority. "Visible to every member" is narrowed to devices that read a verified feed (§5.2). |

## Changes since r2

Revision 3 removes machinery rather than adding it. The KyIdentity notice log, the KyIdentity
audit log, account-wide acknowledgements and the background "pending publish" state are all
gone.

| r2 finding | Change |
|---|---|
| 1 A head was shown before the record was witnessed | A device shows a head only once a **witnessed** record entry contains it (§4.4). The one exception is the device's own just-written head. It is shown as "Not yet recorded for your other devices", and further writes wait. An entry counts only when the seen-heads witness names it. |
| 2 Intermediate entries could not be verified | GET serves every sealed entry, paged. Every entry is checked: digest, signature, decryption and the floor rule. A log is bounded by signed **rollover** entries, which are authenticated compaction (§4.2). |
| 3 Restore notices could be replayed | A notice is per vault. It binds the restored feed head (`From`), `Lost`, the restart `Epoch` and the feed witness checkpoint it was issued against, and it expires by witness-signed time. A restart (`kydrive-vault-feed-restart-v2`) carries the notice digest, so the notice is single use by construction: one vault, one epoch. Notices are stored in KyDrive, which can withhold one (the safe failure) but cannot forge, widen or replay it (§5.1). |
| 4 Account-wide acknowledgements | Acknowledgements are local, per device and per restart. The record carries no acknowledgements. It only says, per vault, which restart a floor moved through (§5.2). |
| 5 Joint restore compared an undefined time | Each entry carries the seen-heads witness's `restored_ms` its writer verified (signed). A device with no record pin is in reduced assurance whenever the witness's stamp is newer, until a pinned device re-anchors the chain (§4.5). |
| 6 Independence of the second witness | Separate host and backup set, a deployment contract, an availability target, and the residual stated (§6.1). The incorrect "no new failure mode" claim is removed. |
| 7 The 64-epoch cap | Backup retention keeps a restorable snapshot inside the window, a lifetime cap of 256 epochs applies per vault, and a defined reseed path covers the rest (§5.3). |
| 8 The self-check could not run `CheckFeed` | It is now a public-head verifier with no member keys. It states which properties it checks and which it cannot (§6.2). |
| 9 Padding and metadata | Fixed-width encoding, fixed ciphertext sizes per bucket, an overflow rule, size caps, retention, and who reads metrics. The assurance case treats timing and bucket changes as metadata (§4.2, Trust boundary). |
| r1-4 The web claim | Unchanged boundary. The owner decided the claim on 17 Dec (§11, decision 1). |

## Changes since r1

| r1 finding | Change (still current unless the r2 table changes it) |
|---|---|
| 1 KyIdentity can replay a record | The record is a hash chain whose head a second witness checks (§4.2). |
| 2 Silent fallback | Superseded by r2-1: publish before display. |
| 3 Merging to the higher head | Every floor is checked on its own against the served history. The same position with a different hash is a fork (§4.3). |
| 4 Web delivery | The guarantee is stated per code-delivery state (§7). |
| 5 Restore acceptance | Operator notices are required for the routine path (§5.1). |
| 6 A manager's later-epoch floor | A restart epoch is chosen above every floor (§5.3). |
| 7 The monitor misses an epoch | All-epoch and `NextUnknown` checks (§6.2). |
| 8–11 | Folded into the r2 rows 8 and 9, §8 and §4.1. |

## 1. Threat model

| # | Event | Built protection | Open |
|---|---|---|---|
| R1 | KyDrive's database restored (honest) | The witness holds newer heads. Devices refuse, KyDrive fences writes, a manager restarts | Operator evidence (§5.1), drill (§6.1) |
| R2 | KyDrive malicious: withholds feed entries, serves an old tree or version | Pin + witness checkpoint + `NextUnknown`. A manifest is bound to its tree entry (`openBegin`) | Only where KyDrive does not serve the client code (§7) |
| R3 | Feed witness restored or replaced | The marker, the `restored_ms` stamp, receipt forwarding | Marker evidence (§6.1) |
| R4 | KyDrive and the feed witness rolled back together | A device whose own pin is past the rollback refuses | Other devices of the account (§4) |
| R5 | One account, several devices | None | §4 |
| R6 | New device, cleared profile, recovered account | `FirstOpen` + witness | §4.5 |
| R7 | A manager, misled by KyDrive, accepts a "restored copy" | A manager signature only | §5 |
| R8 | KyIdentity restored or malicious | None (the record is new) | §4.2, §4.5 |
| R9 | A native client skips checks | Native hosted rollout blocked (#286 §4.4) | §8 |

**Residuals, stated.**

- KyDrive, the feed witness, KyIdentity and the seen-heads witness all rolled back or all
  malicious together, against a device with no local floor.
- A device's own write between its commit and its publication (§4.4), shown to that user as
  not yet recorded.
- Other accounts in the same vault: gossip between members comes after launch.
- Web code that KyDrive serves and nothing verifies (§7).
- An account signing key that is compromised. It can sign any record; that is account
  compromise, not rollback.

## 2. Requirement → built mechanism (#280, #301)

| Requirement | Built | Code | Tests |
|---|---|---|---|
| Monotonic, signed tree head and epoch | Statements, manifests and restarts are `vault.Link`s in a hash chain. Each restart epoch is its own witness log anchored on the membership log (`vault.FeedLog`). Epochs move only through a manager-signed `FeedRestart`. A link has an independent floor once a device has forwarded its receipt | `internal/vault/feed.go` | `TestFeedLogVectors`, `TestFeedRestartSignature` |
| Per-file version counters bound to encrypted metadata | `Revision.Number` is one past the file's last. The manifest is in the chain and binds the ciphertext digest. A downloaded manifest that differs from the tree's is refused | `pkg/vaultclient/tree.go`, `cmd/vault-browser/main_js.go` | `TestCheckFeedRefusesOlderTreeAndVersion` |
| Checks on every open and sync | `VaultSession.open()` checks membership. `loadTree()` must pass `CheckFeed` before files are shown, and nothing is listed, signed or opened while `Tree.Confirmed` is false | `pkg/vaultclient/feed.go`, `web/src/vault/client.ts` | as above |
| Highest seen, on the device | `kydrive-vault-head:`/`kydrive-vault-feed:<user>:<vault>` and a `Session` floor. Damaged pins fail closed | `web/src/vault/client.ts` | `vault.test.tsx` |
| Fail closed | `ErrFeedRolledBack`, "These files are older than before" | `pkg/vaultclient/feed.go` | `TestFeedRefusalsMatchTheWebVault` |
| Restore handling | Feed fence, manager restart, lossless confirm | `internal/drive/vault_feed.go` | `TestCheckFeed…Restore*` |
| Migration | Schema 52 fills epoch-0 links | `fillVaultFeedLinks` | `TestVaultFeedLinksOnSchema52Upgrade` |

## 3. Still open

- **O1** The cross-device floor (§4): R4–R6, R8.
- **O2** Restore acceptance (§5): R7.
- **O3** Deployment and detection (§6): R1, R3.
- **O4** The web boundary (§7): R2.
- **O5** Native conformance (§8): R9.

## 4. Cross-device seen-heads record

### 4.1 Keys

- **Signing:** the account's vault signing key (`hybridsig`, `MemberKey.Signing` in
  `pkg/vaultclient/session.go`), under the domain `kydrive-seen-heads-v1`.
- **Sealing:** age, to the account's vault recipient (`MemberKey.Recipient`). This is not the
  keyring's X-Wing handoff or its app-scoped key-encryption key (KEK).
- **Who verifies:** a device verifies with the public half of the identity it unlocked itself
  (from the hosted keyring or from local storage). It never uses a key that KyIdentity or
  KyDrive supplies.
- **Rotation:** the log anchor includes the key fingerprint.
  - The old log's last entry (kind `successor`) is signed with the old key. It names the new
    public keys and is sealed to both the old and the new recipient.
  - The new log's first entry, signed with the new key, carries the old public signing key.
  - A device holding only the new key trusts the new key, reads the old public key from that
    first entry, and verifies the successor entry with it. It accepts the rotation only when
    each entry names the other's key.
- **Recovery without the old key:** a recovery that lost the old key cannot continue the chain.
  The new log starts with `continuity: none`, and every device without a local floor is in
  reduced assurance for it (§4.5).

### 4.2 The chain

- **Entry.** `SeenEntry` uses a fixed-width binary encoding:
  - a header: org, drive user, writing device, kind (`normal`, `rollover` or `successor`), and
    `seen_restored_ms`;
  - one slot per vault: vault ID; membership `Head`; feed `Head` with its epoch; and `via`, the
    link hash of the restart a floor moved through, or zeros.

  The slot count is padded to a bucket of 16, 64, 256, 1024 or 4096 vaults. Accounts above 4096
  vaults are refused, and hosted plans stay well below that. The ciphertext size is then a
  function of the bucket alone, because the signature has a fixed size.
- **Log.** Entries are `vault.Link`s. The anchor is
  `SHA-256("kydrive-seen-heads-v1" NUL org NUL drive_user NUL key fingerprint NUL log index)`,
  and `Record` is the SHA-256 of the sealed entry.
- **Rollover.** When a log reaches 512 entries, the next write is a `rollover` entry, the last
  entry of log *i*. It is an ordinary entry with the full slots; no link list. Log *i+1*'s
  first entry repeats those slots and cites the rollover's link. The floor rule applies across
  the boundary like any other pair of entries.
- **Compaction refuses while a device could still need it.**
  - On every GET, KyIdentity records the requesting device's `after` position: its record pin,
    or the current log's start for a device with no pin. That position is the device's
    **needed position**.
  - KyIdentity deletes the sealed entries of log *i* only when, for every device linked to the
    account, the needed position is in a later log, or the device has been unlinked (including
    the existing 90-day idle unlink).
  - An unlinked device that is linked again starts with cleared vault state, so it never holds
    a pin into a deleted log.
  - So every entry from any linked device's pin to the head is retained, and the read rule
    below checks every transition with full sealed entries.
  - A device that is served a gap (a requested entry missing) **refuses** with "Can't check
    this workspace against your other devices", like a witness mismatch. It never skips to a
    later log.
- **KyIdentity routes.** Both are authenticated like the other `/api/v1/drive/*` routes, by
  token plus device proof-of-possession. They log no body sizes.
  - `GET /api/v1/drive/seen-heads?log=<i>&after=<seq>` returns up to 64 `(link, sealed entry)`
    pairs.
  - `PUT /api/v1/drive/seen-heads` takes `If-Match: <head hash>`. KyIdentity appends only at
    exactly `seq+1` with `prev = head`, answering 412 otherwise, and returns a receipt signed
    by its seen-heads publisher key.
- **Seen-heads witness.** A second instance of the unchanged `vault-witness` binary, with its
  own key, database, marker and host (§6.1). Its publisher is KyIdentity's seen-heads key.
- **Read rule.** All of these must pass, or the device refuses:
  1. Fetch every entry from the device's record pin (or from the current log's start) to the
     head.
  2. For each entry, check the digest against its link, the hash continuity, the signature,
     and the decryption.
  3. The **floor rule** between each entry and the one before it: every vault slot is kept,
     with the same heads or later ones. A slot whose log changed must carry `via`.
  4. A fresh seen-heads witness checkpoint names exactly the head. When the witness is ahead,
     re-read twice, then refuse.

### 4.3 Using the floors (fork-safe)

- A device's floors for a vault are its local pin and the record head's slot.
- `HistoryInput` and `CheckFeed` take `Pins []Head`. Each floor must, on its own, be held by
  the served history or be covered by a verified restart in the served feed (the record slot's
  `via` must be that restart).
- The same log and sequence with different hashes is `ErrFeedForked`, and neither floor wins.
  Epoch order comes only from restarts in the served feed.
- `CheckFeed` already verifies the served history against each floor. A record slot that names
  a head later than the served feed is a rollback; one the served feed passes is simply older.
  No function chooses between two heads.

### 4.4 Publish before display

1. `CheckFeed` passes and yields head H.
2. If the verified record already holds H (or a head whose feed holds H), go to 4.
3. Otherwise, append an entry with H, forward the receipt, and wait for a seen-heads checkpoint
   naming it. On a 412, re-read, verify and run §4.3 again, at most 3 times. A lost response is
   handled by re-reading: if the record now holds H, the append is done.
4. Save the local pin, then show the files.

If step 3 fails, the device shows nothing newer than its last recorded head. A device whose
local pin equals the served head, and was recorded, opens normally. Anything else gets "Can't
record this workspace for your other devices right now. Try again shortly", and the vault
stays closed.

**The device's own writes (durable write intent).** A feed link is determined by its
predecessor and its record, so the head H a write will produce is known before the write is
sent.

**One writer per vault per device.**

- In the browser, every step below runs inside
  `navigator.locks.request("kydrive-vault-write:<user>:<vault>", {mode: "exclusive"})`. The
  browser grants it to one tab at a time and releases it when that tab closes or crashes.
- If Web Locks is unavailable, the vault is read-only on that browser.
- Native clients use one database transaction plus a per-vault mutex.
- Each intent is stored under its own key,
  `kydrive-vault-intent:<user>:<vault>:<intent_id>`. No tab writes or deletes another intent's
  key.

**Write.** Holding the lock:

1. Run reconciliation (below) on every stored intent for the vault. If any intent remains, the
   write is not sent and the vault shows the hold.
2. Create an `intent_id`: 32 lowercase hex digits. The first 12 are the creation time in Unix
   milliseconds; the other 20 are random (80 bits). Store
   `intent{intent_id, vault, base head B, entry records, H}` in the same persistent storage as
   the pins (localStorage, not session state). If the save fails, the write is not sent.
3. Send the write with `intent_id`. KyDrive commits only when the vault's head is B, and records
   `(vault, intent_id) → committed H` in the same transaction.

**Intent time window (wire contract).**

| Rule | Detail |
|---|---|
| Write window | KyDrive commits a write only within **24 hours** of the time in its `intent_id`, by the server's clock. It checks this before any work, and again under the vault row lock in the commit transaction. A write past the window is refused as cancelled (409). The 24 hours covers a resumable upload session. |
| Future IDs | An `intent_id` more than **5 minutes** in the future (the request-signature clock tolerance) is refused with 400. |
| Retention | KyDrive keeps outcomes for **30 days**, longer than the write window. A cancelled outcome therefore outlives every write that could still carry its ID, and pruning it can never let that write commit. |
| Unknown old intent | Cancelling an unknown intent older than 30 days answers `expired` and records nothing. |

**Reconciliation**, holding the lock, on every open and before every write, for each stored
intent:

- If the verified feed (`CheckFeed` with the device's floors) holds H, publish H (step 3 above).
  Delete the intent only once a seen-heads checkpoint names an entry that holds H.
- Otherwise, call `POST /api/vaults/{id}/intents/{intent_id}/cancel`. In one transaction,
  KyDrive answers `committed H` if the write committed, or records `cancelled` and answers that.
  A later write carrying a cancelled `intent_id` is refused in its commit transaction. Repeating
  the call returns the same answer. Outcomes are kept 30 days (wire contract above).
  - On `committed H`: read the feed again and publish H as above.
  - On `cancelled`, if the verified feed does not hold H: add the intent's evidence to the
    device's **cancelled list**, then delete the intent. The evidence is H and the digests of
    the entry records the write carried (`FeedEntry.Record`, which is position-independent).
  - On `expired`: treat it as unknown and decide from the verified feed. If the feed holds H,
    publish H as above. If not, the write window has long passed, so treat it as `cancelled`.
  - On any other answer, or no answer: keep the intent. The vault stays held, and reads follow
    §4.4.
- Reconciliation never clears an intent merely because the feed's head is still B.

**Cancelled list.**

- It is stored with the pins: `kydrive-vault-cancelled:<user>:<vault>` in the browser, or the
  same transaction as the pins for native clients.
- It is written under the per-vault lock, before the intent is deleted.
- It is kept for the **vault's lifetime** and never pruned. KyDrive's 30-day outcome retention
  does not bound it, because a malicious KyDrive can ignore its own 24-hour window.
- The cap is 256 cancelled records per vault per device; cancellations are rare.
  - A cancellation that would exceed the cap is not recorded and the intent is kept, so the
    vault stays held.
  - The device shows "This workspace has too many cancelled changes on this device. Ask a
    manager to move it to a new workspace" and the manager reseeds it (§5.3).
- A damaged or unreadable list closes the vault, as damaged pins do.
- A cleared profile loses the list; that is the same residual as a cleared intent (below).

**Late commit after a clear.** On every `CheckFeed`, a served feed is refused if it holds a head
on the cancelled list, or an entry whose record digest is on it, at any position. Only a KyDrive
breaking its cancel contract can produce that.

- The device refuses the vault: "A change this device cancelled was saved anyway. Tell your
  administrator."
- It does not publish H.
- This is the R2 refusal path.

**Two tabs writing at once.** Tab 1 holds the lock through step 3 and until the response or a
timeout. Tab 2 waits for the lock, then reconciles tab 1's intent before step 1. If that
intent is published or cancelled, tab 2 re-reads the feed and writes on the new head. If it is
still unresolved, tab 2's write is not sent and the hold is shown. If tab 1 crashes, the lock is
released and tab 2 reconciles tab 1's stored intent. Every tab shows the hold and the "Not yet
recorded for your other devices" marker while any intent for the vault exists. A damaged or
unreadable intent closes the vault, as damaged pins do.

The one residual is a profile cleared while an intent exists. That device is then a new device
(§4.5), and H is held only by KyDrive and the feed witness until another device publishes it.

### 4.5 Reduced assurance

A device with no local floor for a vault is in **reduced assurance** when any of these holds:

- the record has no slot for the vault;
- the log is `continuity: none`;
- the seen-heads witness checkpoint's `restored_ms` is newer than the head entry's
  `seen_restored_ms`. That means no device has re-anchored the chain since the witness's own
  restore.

A device with a record pin re-anchors after such a restore: it checks the chain against its pin
and appends an entry carrying the new `seen_restored_ms`.

In reduced assurance the device shows: "This device has no earlier record of this workspace to
compare with. Its files match what the witness holds now, but this can't show whether they are
the newest." The choices are **Open** and **Cancel**, per vault and per device. The same rule
replaces a first open with no record.

A device that has a local floor uses it in every case. If the record or its witness is
unavailable, §4.4 applies.

## 5. Restore acceptance

### 5.1 Routine acceptance needs a bound operator notice

- **Notice.** `RestoreNotice` (domain `kydrive-restore-notice-v1`) contains:
  - a unique 128-bit `restore_id`;
  - the deployment ID (from the clients' signed configuration);
  - the vault ID;
  - `From` (the restored feed head), `Lost`, and the restart `Epoch`;
  - the feed witness checkpoint `Lost` was read from (head, `issued_ms`, `restored_ms`);
  - `expires_ms`, at most 7 days after that checkpoint's `issued_ms`.
- **Issuing.** The operator runs a new `kydrive vault restore-notices` command after runbook step 3. It lists
  each fenced vault whose feed witness is ahead and proposes the epoch §5.3 gives. The operator
  signs the batch on the offline signer and loads it into KyDrive.
- **Checks.** A device accepts a notice, and KyDrive accepts a restart citing one, only if
  all of these hold. Otherwise the notice is refused and the routine button is not shown:
  - the signature verifies with a configured operator key, and the deployment ID equals the
    configured one;
  - the notice's vault, `From`, `Lost` and `Epoch` are **exactly equal** to the restart's
    fields. The device signs a restart with those values and no others, and §5.3's epoch rule
    must produce the same `Epoch`, or it refuses;
  - the notice's embedded checkpoint verifies with the feed witness key and names exactly
    `Lost`;
  - a fresh feed witness checkpoint (the one the restart already needs, `VerifyCheckpoint`'s
    5-minute freshness against the device clock) names exactly `Lost`, has the **same
    `restored_ms`** as the embedded one, and an `issued_ms` no earlier than the embedded one
    and before `expires_ms`;
  - `Lost` is at least each of the device's own floors in that log. If not, it refuses, because
    the notice does not cover what this device saw.

  A witness whose clock runs backwards produces checkpoints that fail the device's freshness
  check. Witness clock health is monitored by the fleet monitor, as for NTP today.
- **Binding.** `FeedRestart` v2 (`kydrive-vault-feed-restart-v2`) adds `Notice`, the notice's
  digest, or zeros. KyDrive and every device check that a non-zero `Notice` matches. A notice
  names one epoch of one vault, and an epoch is started once, so a notice is single use.
  Reusing it for another restored head, another vault or a later restore fails the `From`,
  vault or `Epoch` check.
- **Storage.** Notices are stored in KyDrive. KyDrive can withhold one, which leaves no routine
  button, the safe failure. It cannot forge, widen or replay one.
- **Key custody.**
  - The operator restore key is new and kept offline, held with the witness key's escrow but
    separate from it.
  - The signing configuration lists at most two keys, for rotation.
  - Removing a key from the configuration revokes it.
  - Each signing session is logged in the private ops repository with the batch digest.
- **With a valid notice,** the manager sees **Accept the restored copy**. The confirmation shows
  the backup time, the lost range ("changes from <time> to <time>, sequences a–b") and the
  notice's `restore_id`.
- **Without one,** the manager sees "No restore was announced for this drive. Contact your
  administrator." There is no routine button.

### 5.2 Discard without a notice, and per-device acknowledgement

- **Discard.** The manager menu, not the refusal screen, offers **Discard newer changes…**. It
  requires a fresh KyIdentity sign-in, shows the exact range, asks the manager to type the
  workspace name, and signs a restart with `Notice` zero.
  - The restart is a witnessed link in the feed, visible to every member whose device reads a
    verified feed. That is the cryptographic record.
  - KyDrive also reports each accepted restart (vault, restart link hash, notice digest or zero,
    time) to the fleet monitor's append-only event log, which sits outside KyDrive's restore
    set. A failed report is retried and alerts. The log is an operator trail, never an
    authority for accepting a restart.
- **Acknowledgement.** A device whose floor (local, or from a record entry it verified) a
  restart covers shows a blocking notice before opening the vault: "<manager> accepted the loss
  of changes made between <time> and <time> on <date> (restored from a backup | no restore was
  announced)."
  - The choices are **Open the restored copy** and **Not now**.
  - The choice is stored on **this device only**, keyed by vault and restart link hash, next to
    the pins.
  - Another device's choice never changes it. The record carries no acknowledgements; its slot
    shows only which restart (`via`) the floor moved through.
  - A recovered or new profile has no stored choices and asks again for any restart that covers
    a floor it holds.

### 5.3 Epoch choice and limits

- **Signing.** `SignFeedRestart(floors []Head)` sets
  `Epoch = max(first epoch the witness does not know, highest floor epoch + 1)`. Epochs it
  skips are acknowledged as lost whole. Within the current log, `Lost` can extend to a floor
  only under a non-zero `restored_ms`, as today.
- **Per restart:** at most 64 epochs ahead, as today (`maxEpochSkip`, and the server's check in
  `internal/drive/vault_feed.go`).
- **Per vault:** at most 256 epochs over the vault's lifetime. This bounds the epoch walk in
  `FeedLogs`, in the self-check and in every open. Both the server and the devices refuse a
  restart past it.
- **Retention.** KyDrive backups are kept daily for 30 days. A restore always uses the newest
  good backup, and epochs advance only with restores. At 32 epochs in one vault, an alert pages
  the operator, and the runbook stops further restores until the cause is found. The 64-epoch
  limit is enforced by the server and the devices either way.
- **Reseed** (outside the window, or at the lifetime cap) is a **new vault, not a recovery**.
  - The manager confirms a loss disclosure ("Changes after <time> can't be recovered in this
    workspace").
  - The files are copied from devices that hold them; files that no device holds are listed as
    unavailable.
  - The old vault stays read-only, with its floors and records unchanged.
  - Rollback protection for the new vault starts at its own first witnessed head.

## 6. Deployment and detection

### 6.1 Deployment contract (private runbook, drilled on staging)

- **Seen-heads witness host.** It runs on a host separate from the feed witness and from the
  cell, with a different backup set and snapshot policy. Each witness's marker sits on a volume
  its snapshots exclude. There is no `SameFilesystem` warning at startup.
- **Connections.** Clients reach both witnesses over TLS 1.3 with pinned keys.
- **Availability target.** Each witness: 99.9 % monthly, measured by the fleet monitor. If the
  seen-heads witness or KyIdentity is down, vaults with a new head and devices with no local
  floor stay closed (§4.4). That is a real new dependency, accepted for the guarantee.
- **Drill** on `staging.krotri.app`, with two profiles of one account and a second account,
  recorded as dated private evidence. It covers:
  - a KyDrive restore with a notice, and one without;
  - KyDrive and the feed witness restored together;
  - KyIdentity and the seen-heads witness restored together;
  - a seen-heads witness outage;
  - a backup that predates a restart;
  - the time to recover for each case.
- **Residual.** Shared administration of all four systems by one operator remains. It is a
  stated residual, not an independent failure domain.

### 6.2 Divergence self-check (advisory)

KyDrive holds no member keys, so the job does not run `CheckFeed`. It checks only public data:

- For each vault and each epoch `e` up to the current one, it computes
  `vault.FeedLog(membership log, e)` and its own stored head of that log (from
  `link_sequence`/`link_previous`). It reads the feed witness's `GET /v1/logs/{log}` and verifies
  the checkpoint with the witness key.
- It counts a vault as **divergent** when the witness head is not KyDrive's head, or when the
  witness knows epoch `current+1`.
- **Cannot check:** signatures, entry content, or anything only members can decrypt. It cannot
  detect a malicious KyDrive, which can lie to itself; client refusal stays the control.
- **Metrics, one series each, no labels:** `kydrive_vault_witness_divergent`,
  `…_restore_marked`, `…_check_errors` and `…_sweep_completed_timestamp`. Only the fleet
  monitor's scrape account reads them. The monitor alerts on any divergence, unexpected
  restore marks, persistent errors, or a sweep older than 30 minutes.

## 7. Web code-delivery boundary

| Client state | Protects against |
|---|---|
| A signed native app, or a web page **Verified by Krotri Verify** (hash-pinned release, extension verdict per the KyVerify notice contract) | R1–R9 as designed, with the §1 residuals |
| A web page showing the always-on **"Code not verified: you're trusting Krotri's servers for this page."** | Honest restores and rolled-back witnesses or KyIdentity (R1, R3–R6, R8). **Not** a malicious KyDrive (R2, R7), which can serve code without these checks |

Product copy and the assurance case claim protection against a malicious server only for the
first row. Org admins can require the first row for key operations with Krotri Verify's
`require_verified` policy. The separate-origin browser vault stays staging-only (Q13). Until
the signed Krotri Verify envelope is published (`docs/VERIFYING-RELEASES.md`), the hosted web
app is in the second row (owner decision, 17 Dec; §11).

## 8. Native clients (phase 2)

- **Fixture.** `pkg/vaultclient/vaulttest` exports JSON scenarios:
  - **feed:** a dropped statement, a dropped manifest, a fork at the pin, a missing restart, a
    restart covering the pin, skipped epochs, the witness ahead, a fresh device behind the
    witness;
  - **record:** a stale or replayed record, an intermediate entry that drops a floor, a fork
    against the local pin, a 412 race, an outage with and without a floor, reduced assurance,
    a rollover, a gap in a compacted log, a write intent at each crash point, a cancelled intent;
  - **restore:** a bound notice, notice reuse, a `Lost` or `restored_ms` mismatch, per-device
    acknowledgement.
- **Real-path tests.** Native hosted rollout (#286 §4.4) requires each client to pass the
  fixture through its real keystore-backed storage and request layer.

## 9. Changes by component

| Component | Change |
|---|---|
| `pkg/vaultclient` | `Pins []Head`; `ErrFeedForked`; `SeenEntry` (encode, pad, seal, sign and verify, the floor rule, rollover); `RestoreNotice`; `FeedRestart` v2 with `Notice`; `SignFeedRestart(floors)`; the epoch cap; `vaulttest` |
| `internal/vault` | `FeedRestart` v2 domain and field; golden vectors |
| `internal/drive` | `intent_id` on writes, the outcome table (committed or cancelled, kept 30 days) and the cancel route; check `Notice` on a restart; notice storage and route; the exact notice equality checks; the 256-epoch cap; the self-check job and metrics; restart reports to the fleet monitor's event log |
| `cmd/vault-browser` (WebAssembly) | Bridge the new functions |
| `web/` | Publish before display; the per-vault Web Lock and per-intent keys, reconciliation, the lifetime cancelled list (H and record digests, cap 256) and the "Not yet recorded" marker; reduced assurance; notice-gated acceptance; the discard path; per-device acknowledgements |
| `cmd/vault-witness` | None (a second instance) |
| KyIdentity (separate PR) | Seen-heads GET/PUT with an exact `If-Match`, paging, per-device needed positions, and compaction only past every linked device's needed position, and the publisher key |
| Ops (private) | The second witness host, the offline restore key, the notice tool, the drill, and alerts |
| Docs | `VAULT-INTEGRATION.md` runbook step 3 (notices), `ASSURANCE-CASE.md` (§7 rows, residuals, metadata), the rollback design's residuals, `CHANGELOG.md`, and the owning AGENTS files |

## 10. Required tests

- **Record:**
  - KyIdentity replays an older entry, so the witness head does not match: refused;
  - an intermediate entry drops a floor and a later one restores it: refused, including on a
    fresh device;
  - a bad digest, signature, account or vault: refused, never ignored;
  - a rollover: accepted, and a forged rollover refused;
  - KyIdentity and the seen-heads witness restored, with no local floor: reduced assurance;
  - after a pinned device re-anchors: normal open;
  - an exact `If-Match`, a lost PUT response, and three 412s.
- **Write intent:**
  - `TestVaultWriteIntentDelayedCommit` (`internal/api`, real witness): the write is held in
    the server by a test hook and its response dropped, the device reloads, and reconciliation
    sees head B and keeps the intent. It then covers:
    - (a) cancel answers `cancelled`, and the released write is refused;
    - (b) the write commits before the cancel, the cancel answers `committed H`, and H is
      published before the intent is deleted;
    - (c) a fake KyDrive commits after `cancelled`, and the device refuses with the
      late-commit message.
  - `TestVaultWriteIntentSurvivesPrune` (`internal/api`): after the outcome is pruned, the
    delayed write is still refused by its ID's age; a cancel of an unknown intent older than
    30 days answers `expired` and records nothing; an ID more than 5 minutes ahead gets 400.
  - `TestCancelledRecordsOutlivePrune` (`pkg/vaultclient`): a server that prunes the outcome
    and then commits the cancelled write is refused, whether the records sit at the original
    position or after other entries (a different H). The list survives a reload. The 257th
    cancellation keeps the vault held, and a damaged list closes it.
  - The `web/src/vault/vault.test.tsx` cases cover a crash before the save, after the save,
    after the commit and after the publish; a damaged intent; Web Locks unavailable (the vault
    is read-only); and another device opening during each step.
- **Two tabs:** `two tabs write the same vault` (`web/browser`, Playwright, two pages of one
  context):
  - both start a write together; exactly one is sent first;
  - the second runs after reconciling the first;
  - neither intent key is overwritten or deleted by the other tab;
  - a variant closes tab 1 mid-write, and tab 2 reconciles its intent.
- **Compaction:**
  - `TestSeenHeadsCompactionWaitsForPins` (KyIdentity): a log is not compacted while one
    linked device's needed position is in it; it is compacted after that device moves on or is
    unlinked; a GET into a compacted log returns a gap.
  - `TestSeenHeadsDropAndRestoreBeforeRollover` (`pkg/vaultclient`): a signed entry lowers a
    floor and a later one, before and across a rollover, restores it. A device pinned before
    the drop is refused. A device served a gap is refused.
  - A rotation across a rollover is accepted.
- **Publish before display:**
  - a lost PUT, a stalled witness, and A and B opening at once, at each step of §4.4. B never
    shows a head the record does not hold;
  - a device's own write before publication: marker shown, next write held;
  - an outage with an equal recorded pin (opens) and without one (closed).
- **Forks:**
  - the same sequence with a different hash;
  - an epoch the served restart chain does not reach;
  - a `via` that does not match the served restart.
- **Restore:**
  - KyDrive divergence with no notice: no routine button;
  - a notice reused for another head, vault or epoch, or after a later restore: refused;
  - a restart differing from its notice only in `Lost`, and one whose fresh checkpoint differs
    only in `restored_ms`: refused, on the device and the server;
  - an expired notice, by witness time: refused;
  - a discard restart is visible to every member;
  - A acknowledges while B refuses: B stays closed, and a new profile asks again;
  - a manager's later-epoch floor covered on the server and the client;
  - exactly 64 epochs accepted and 65 refused;
  - the 256 lifetime cap.
- **Self-check:** a restore to epoch E while the witness knows E+1; a missing checkpoint; a poll
  failure; no per-vault labels.
- **Mutation checks:** removing any floor check, the record witness check, the floor rule, or
  the notice binding fails a test.
- **KyIdentity:** paging; account isolation; retention; account deletion removes the logs.
- **Native:** §8 through real storage. **Drill:** §6.1, recorded as evidence.

## 11. Decisions (owner, 17 Dec)

1. **Web launch claim:** the hosted web app claims the second row of §7 only, protection
   against honest restores, until the Krotri Verify envelope ships. This is recorded in
   `docs/agents/user-preferences.md`.
2. **Seen-heads witness:** a separate small VM, at another provider or location from the feed
   witness, with its own backups. The exact host is proposed before anything is created.
3. **Vault closed when the record cannot be written:** yes (§4.4), with a 99.9 % availability
   target.
4. **Operator restore key:** a new key, escrowed separately from the witness key.
5. **Lifetime cap of 256 epochs and reseed:** yes (§5.3).
6. **Member gossip:** after launch.

## Trust boundary

- **KyIdentity** holds sealed, fixed-size entries per account. It sees the account, the times
  of appends, sequence numbers, and bucket changes (a coarse vault count). These are metadata
  in the assurance case. It can withhold or replay entries; replay fails the seen-heads witness
  check unless that witness is rolled back too.
- **The seen-heads witness** holds an opaque head per account log, plus its update cadence. It
  is the existing binary.
- **The operator restore key** is offline. A notice opens only the routine acceptance UI, for
  one vault and one epoch; a manager's signature is still required.
- **KyDrive** stores notices (it can withhold, not forge) and exports four unlabelled
  aggregate metrics, read only by the monitor. There is no new per-vault route.
- **Web pages** served by KyDrive are trusted only as §7 states.
- **No change** to the feed witness binary or checkpoint bytes. `FeedRestart` gains a v2
  domain with `Notice`.
