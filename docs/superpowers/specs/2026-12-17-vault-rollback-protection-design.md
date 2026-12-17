# Vault rollback protection: launch closure

Status: design, revision 4 (17 Dec 2026), after council rounds 1–3. Round 4 was approved by
the owner and is limited to the r3 fixes. Nothing here is built. Council ruling: the cross-device record (§4) blocks the hosted web launch.

This design covers the launch item "Drive rollback protection". A server that is malicious,
or restored from a backup, must not silently serve an older encrypted tree or file version to
a client that has already seen a newer one. Most of this is built:

- membership pins and the witness marker (#280, the
  [witness rollback design](2026-12-06-vault-witness-rollback.md));
- the feed log (#301, merged 16 Dec; section "Tree and file rollback: the feed log" of the same
  design).

This document does not redesign that work. It maps the launch item to the built mechanisms
(§2), names what is open (§3), and designs the remaining pieces (§4–§8).

## Changes since r3

Revision 4 makes only the r3 fixes. It adds no new mechanism beyond what they require.

| r3 finding | Change |
|---|---|
| 1 The own write had no durable state | Before sending a write, the device stores a **write intent**: the base head, the entry records, and the head H they produce, which is computable in advance. The intent is stored in the same storage as the pins, and it is also the write hold. If that storage fails, the write is not sent. On every open, and before any write, an intent is reconciled against the served feed and the witnessed record. A lost commit response is resolved the same way. A damaged intent closes the vault (§4.4). |
| 2 Rollover deletion broke old pins | A rollover entry now carries its log's full, padded link list. It is the signed bridge. KyIdentity keeps every rollover entry for the account's lifetime and deletes only the middle entries of older logs. A device with an old pin verifies the pin against that list, the chain of rollovers, and its own stored slots (§4.2). |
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
| r1-4 The web claim | Unchanged boundary. It stays open until the owner records the claim (question 1). |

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
- **Rollover (the signed bridge).** When a log reaches 511 entries, the next write is a
  `rollover` entry, the last entry of log *i*.
  - It carries the full slots and the list of every link in log *i*, padded to 512 (about
    40 KB).
  - Only a device that has verified every entry of log *i*, the floor rule included, writes it.
    Its signature attests to that check.
  - Log *i+1* starts with the same slots, citing the rollover's link.
  - KyIdentity keeps the current and previous logs in full, and **every rollover entry for the
    account's lifetime**. Only the middle entries of older logs are deleted.
- **Verifying from a pin in a compacted log *j*.** All of these must pass:
  1. the pin's link is in log *j*'s rollover link list, and the list is hash-continuous up to
     the rollover's own link;
  2. the seen-heads witness's checkpoint for log *j* names that rollover link exactly;
  3. the rollover's slots keep every slot of the device's pinned entry under the floor rule.
     The device stores the decrypted slots of its record pin next to the pin for this;
  4. each later rollover verifies the same way, up to the current log, which is then checked
     in full.

  A device with no record pin starts at the current log.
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

1. Before sending, the device stores `intent{vault, base head B, entry records, H}` in the same
   storage as its pins: browser localStorage under `kydrive-vault-intent:<user>:<vault>`, not
   session state, or one transaction for native clients. The read, the check and the save
   happen with no await between them. If an intent already exists for the vault, or the save
   fails, the write is not sent. The intent is the write hold.
2. The device sends the write. Whether or not a response arrives, it reconciles as below.
3. **Reconciliation** runs on every open and before every write while an intent exists. The
   device reads the served feed and runs `CheckFeed` with its floors.
   - If the verified feed holds H, the device publishes H (step 3 above), then deletes the
     intent.
   - If the feed's head is B and the feed witness names B, the write did not commit. The
     device deletes the intent.
   - Anything else leaves the intent in place and the vault refuses, as for a rollback.
4. Until the intent is deleted, the vault shows H with the marker "Not yet recorded for your
   other devices", and other tabs on the device see the same intent and the same hold. A
   damaged or unreadable intent closes the vault, as damaged pins do.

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
app is in the second row. This item stays open until the owner records that claim
(question 1).

## 8. Native clients (phase 2)

- **Fixture.** `pkg/vaultclient/vaulttest` exports JSON scenarios:
  - **feed:** a dropped statement, a dropped manifest, a fork at the pin, a missing restart, a
    restart covering the pin, skipped epochs, the witness ahead, a fresh device behind the
    witness;
  - **record:** a stale or replayed record, an intermediate entry that drops a floor, a fork
    against the local pin, a 412 race, an outage with and without a floor, reduced assurance,
    a rollover, a pin in a compacted log, a write intent at each crash point;
  - **restore:** a bound notice, notice reuse, a `Lost` or `restored_ms` mismatch, per-device
    acknowledgement.
- **Real-path tests.** Native hosted rollout (#286 §4.4) requires each client to pass the
  fixture through its real keystore-backed storage and request layer.

## 9. Changes by component

| Component | Change |
|---|---|
| `pkg/vaultclient` | `Pins []Head`; `ErrFeedForked`; `SeenEntry` (encode, pad, seal, sign and verify, the floor rule, rollover); `RestoreNotice`; `FeedRestart` v2 with `Notice`; `SignFeedRestart(floors)`; the epoch cap; `vaulttest` |
| `internal/vault` | `FeedRestart` v2 domain and field; golden vectors |
| `internal/drive` | Check `Notice` on a restart; notice storage and route; the exact notice equality checks; the 256-epoch cap; the self-check job and metrics; restart reports to the fleet monitor's event log |
| `cmd/vault-browser` (WebAssembly) | Bridge the new functions |
| `web/` | Publish before display; the durable write intent (`kydrive-vault-intent:`), its reconciliation and the "Not yet recorded" marker; reduced assurance; notice-gated acceptance; the discard path; per-device acknowledgements |
| `cmd/vault-witness` | None (a second instance) |
| KyIdentity (separate PR) | Seen-heads GET/PUT with an exact `If-Match`, paging, retention (the current and previous logs in full, every rollover for the account's lifetime), and the publisher key |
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
- **Write intent:** a crash or lost response at each step (before the save, after the save,
  after the commit, after the publish), a reload, a second tab, a damaged intent, and another
  device opening during each step. The vault never shows or writes past an unreconciled
  intent.
- **Rollover:** a pin three rollovers old verifies; a floor dropped just before a rollover is
  refused; a rollover whose link list omits the pin, or that the witness does not name, is
  refused; a rotation across a rollover is accepted.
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

## 11. Questions for the owner

1. **What does the web launch claim?** Recommendation: the second row of §7 (honest-restore
   protection only) until the Krotri Verify envelope ships, recorded in `docs/agents/user-preferences.md`.
2. **Where does the seen-heads witness run?** Recommendation: a small separate VM with another
   provider or location from the feed witness, with its own backups.
3. **Hold the vault closed when the record cannot be written?** Recommendation: **yes** (§4.4),
   with the 99.9 % target. The alternative weakens the guarantee to "best effort".
4. **The operator restore key: new or escrowed?** Recommendation: **new**, escrowed alongside but
   separate from the witness key.
5. **Lifetime cap of 256 epochs and reseed?** Recommendation: **yes**. A vault restarted 256
   times is an incident, not a workflow.
6. **When does member gossip come?** Recommendation: after launch.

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
