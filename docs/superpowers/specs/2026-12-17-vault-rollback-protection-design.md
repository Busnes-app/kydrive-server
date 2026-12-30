# Vault rollback protection: launch closure

Status: **Approved** by the owner, 17 Dec 2026 (revision 5, after council rounds 1–4), and
amended by the owner's launch decision of 18 Dec (§11, decision 7): the product launches
**without** the seen-heads witness, which moves to after launch (row 5). Build progress is in
§9.1. The cross-device record (§4) still blocks the hosted web launch. The owner's decisions
are in §11. Revised 18 Dec to match row 7 (#315 at `5dc3f41`): the record caps (the owner's
option C), the too-many-cancelled message, the missing `identity_origin` rule, the KyIdentity
quota and `409 seen_heads_full` (see "Changes since approval"); to #315 at `c436cec`: the
vault hold (§4.4); to #315 at `abdf566`: the cancellation reserve for a full record (§4.2)
and the reseed's once-per-account limit (§4.4); and to #315 at `beab9e9` with KyIdentity #475:
the reserve covers the count limits, and no vault opens without it (§4.2). If the council's review of #315 changes the
caps, this spec follows.

**Launch configuration.** Wherever this spec says the seen-heads witness checks, names or
restores something, that applies once row 5 ships. Until then §4.2 "Launch read rule" and
§4.4 "Launch publish rule" apply, and the record's freshness rests on a live read from
KyIdentity, not on a witness (§4.2).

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

- **30 Dec, release of a closed workspace (§5.4):** on a hosted server, staff can let one manager save the
  files of a workspace that no device can open again after a restore. Decision 8 (§11).
- **24 Dec, changes name their place:** every tree statement and file version now signs the hash of the feed
  head it was made for (`after`), and is valid directly after that head and nowhere else. A write that didn't
  get its place is therefore dead for every device without a record of it.
  - It replaces, for these writes, §4.4's rule that a refused or lost write is put on the cancelled list and
    published as evidence: once the verified feed went on from the intent's base without it, or KyDrive answered
    `cancelled` or `expired`, the intent is deleted and nothing is recorded. The same content is signed again for
    the next head.
  - While the feed's head is still the intent's base, only KyDrive's word says that the write won't come. The
    device keeps it aside (`kydrive-vault-refused:<user>:<vault>`); if it comes after all, the vault stays open and the
    page says so. It holds nothing the user didn't ask for, at the place it was asked for.
  - Cancelled lists, evidence, holds and their caps from before keep their rules and grow no more. After the first
    entry with `after` a feed may hold none without it.
  - Tests: `TestChangesHoldAtOnePlace`, `TestSettlePlacedIntent`, vaulttest `place/`,
    `TestOneChangeTakesAPlaceAcrossReplicas`.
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
  - The list is capped at 4096 records per vault per device. On overflow the vault becomes
    read-only and the manager reseeds it (§4.4).
  - There is no device-side 24-hour check, because `intent_id` travels in a request header and
    is not part of the signed entries.
  - Tests: `TestVaultWriteIntentSurvivesPrune` (server) and `TestCancelledRecordsOutlivePrune`
    (`pkg/vaultclient`, row 2).
- **18 Dec, owner decision 7: launch without the seen-heads witness.** Row 5 moves to after
  launch. The accepted residual is in §1, the launch read and publish rules in §4.2 and §4.4,
  the deployment contract and drill in §6.1, and the build rows in §9.1.
- **18 Dec, Security review: cancellation evidence is shared across devices.** A device that
  cancels a write also records the evidence in the account's seen-heads record, and every
  device of the account checks the record's evidence before it publishes or shows a feed head
  (§4.4 "Shared cancellation evidence"). The entry format gains a bounded evidence section.
- **18 Dec, Security review: no open without a fresh record read.** The equal-pin outage
  exception is removed. A vault stays closed whenever the record cannot be read fresh, even
  when the served head equals the local pin (§4.4). This extends decision 3 from writes to
  reads (§11).
- **18 Dec, row 7 (#315) council round 1 and the owner's option C: caps, the held vault and
  configuration.**
  - Every write KyDrive refuses, a 409 included, is cancelled with evidence. The caps are 4096
    cancelled records and evidence items per vault (about 2048 conflicts) and 5,632 evidence
    items per account, lifetime. Evidence is padded to 64, 256, 1024, 4096 or 5632 items
    (§4.2, §4.4).
  - An account holds at most 256 vaults, with slots padded to 16, 64 or 256 (§4.2).
  - These are option C, kept until KyIdentity's per-account quota rises past 512 MiB
    (KyIdentity #473): two full logs at the largest buckets are 468,513,056 bytes, 87.3% of the
    536,870,912-byte quota. The 2 MiB entry limit is unchanged (§4.2 "Quota at launch", §9.1).
  - A vault past a cap stays readable and read-only, and keeps its intent, list and evidence
    (§4.4).
  - A cancellation a cap stops records the vault's **hold** in its slot, never the head
    alone, so every device of the account stops at the held head (§4.2, §4.4).
  - `409 seen_heads_full` holds the vault with its evidence kept, whatever the caps (§4.2).
  - A missing `identity_origin` is a configuration error: no vault opens (§4.4).
- **18 Dec, row 7 (#315) review: the reseed works once per account, and a full record still
  learns of a cancellation.**
  - Evidence is kept account-wide under the 5,632 cap, so a vault that reaches its own 4,096
    leaves 1,536 items for the whole account: about 768 refused writes, shared by the reseeded
    vault and every other vault, before the account cap, which has no recovery at launch. The
    reseed is therefore a recovery once per account, and the read-only messages say so (§4.4
    "Caps").
  - Holding the cancelling device alone on `409 seen_heads_full` let another device accept the
    cancelled write once space was freed. A cancellation KyIdentity refuses for space is now
    recorded from KyIdentity's cancellation reserve, the evidence first and then one hold of
    every vault (§4.2 "A full record and a cancellation"). The reserve covers every limit that
    answers `409 seen_heads_full`, the byte limit and the live-pin and device-row counts, and no
    vault opens against a KyIdentity without it, so no device is left holding a cancellation
    alone.

## Changes since r4

The revision tables below are history. Where they say an entry or the record is witnessed,
that holds from row 5; the launch configuration (§4.2, §4.4) replaces it until then.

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
| 5 The notice clock (non-blocking) | Notice lifetime is at most 7 days, and witness time may not regress. The existing device-clock check (at most 5 minutes old, 2 minutes ahead) bounds the witness clock (§5.1). |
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
| R8 | KyIdentity restored or malicious | None (the record is new) | At launch: a device's record pin only (§4.2). Row 5: the seen-heads witness (§4.2, §4.5) |
| R9 | A native client skips checks | Native hosted rollout blocked (#286 §4.4) | §8 |

**Residuals, stated.**

- **At launch (owner decision 7, 18 Dec):** protection rests on one feed witness, the
  devices' own floors, the KyIdentity record read live, and the honest-restore runbook. An
  unannounced KyIdentity rollback, from an accidental restore or from tampering, is not
  detected by a device with no local floor for the vault and no record pin (a new device or a
  cleared browser). In the worst case such a device accepts an older vault state, for example
  an older member list, until the rollback is noticed. A device with a record pin detects a
  record older than its pin, but not one rolled back to a point at or after its pin. Row 5
  closes this residual.
- After row 5: KyDrive, the feed witness, KyIdentity and the seen-heads witness all rolled back
  or all malicious together, against a device with no local floor.
- A cancelled write placed in the feed by a KyDrive that breaks its cancel contract, between
  KyDrive's `cancelled` answer and the moment the account's record holds the evidence, can be
  accepted by another device of the account that opens in that window. Once the record holds
  the evidence, every device of the account refuses the vault (§4.4).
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
  - one slot per vault: vault ID; membership `Head`; feed `Head` with its epoch; `via`, the
    link hash of the restart a floor moved through, or zeros; and the one-byte **hold** (0 or
    1, §4.4 "Caps"). The floor rule keeps a hold and, while it is set, the slot's feed head,
    epoch and `via` unchanged.

  - an **evidence section** (encoding version 2, §4.4 "Shared cancellation evidence"): one
    item per cancelled head or cancelled entry record, each the vault ID, the kind (head or
    entry record) and the 32-byte digest (the head's link hash, or `FeedEntry.Record`). Items
    are sorted and unique.

  The slot count is padded to a bucket of 16, 64 or 256 vaults. An account holds at most 256
  vaults: a 257th is refused before it is created, and a vault the record has no slot for never
  opens ("This account has reached its limit of 256 encrypted workspaces"). The evidence
  section is padded on its own to 64, 256, 1024, 4096 or 5632 items, and is always present (64
  items at least), so an account that never cancelled looks like one that did a few times.
  More than 5,632 items per account, or 4096 per vault, is refused (§4.4). The ciphertext size
  is then a function of the two buckets alone, because the signature has a fixed size.

  The largest entry (256 slots, 5632 items) is 338,423 bytes sealed and 451,232 as base64, as
  KyIdentity stores it; that is under KyIdentity's 2 MiB sealed-entry limit, which is
  unchanged. Its receipt (the signature as base64) adds 4,520 bytes, so KyIdentity #473's
  measure (base64 plus receipt) counts 455,752 bytes against the quota. Today `stored_bytes`
  counts the 451,232 alone, so 455,752 is the upper bound.
  A full log is 512 entries, its rollover and the next log's first entry (514). A device pinned
  in the older log keeps both logs retained, so the caps are sized for two full logs:
  2 × 514 × 455,752 = 468,513,056 bytes, 87.3% of the per-account quota of 536,870,912 bytes
  (512 MiB). `TestSeenSizesAgainstKyIdentityLimits` checks the entry limit and the two logs
  against the quota (§9.1).

  **Quota at launch.** KyIdentity's per-account quota stays at 512 MiB until KyIdentity #473
  ships; the caps above (the owner's option C, 18 Dec) are kept until it rises. KyIdentity
  answers `409 seen_heads_full` when the account's retained bytes, live pins (64) or device
  rows (256) are used up. An append is refused only for the bytes: it adds no pin or device
  row, and the two counts refuse only a pin. A device must handle the answer whatever the caps
  are.
  Compaction deletes only logs before the earliest live pin's log, so a stale device pinned in
  an older log keeps that log and every later one retained until it moves its pin or is
  unlinked (by itself, or after 90 days idle). An account can therefore retain more than two
  logs and be full below the caps. Row 7 (#315 at `5dc3f41`) handles the answer as
  `record_full`:
  - the device stores its cancelled list and keeps the intent before the refusal surfaces, so
    nothing is lost and the cancellation evidence is published later;
  - a vault whose head the record already holds shows its files read-only and refuses writes;
    a vault with a head the record lacks stays closed;
  - every open still reads the record fresh and checks the feed against it;
  - once there is room (an unused device removed, a pin moved on, the idle unlink, or a larger
    quota), the next open publishes what was held;
  - a fresh device shows only heads the record already holds;
  - the message is KyIdentity #473 §8.6's, by scope: "This account's device record is full.
    Remove devices you no longer use, or ask your administrator." or, for an organisation or
    instance, "Your organisation's device records are full. Tell your administrator."

  **A full record and a cancellation.** Holding the vault on the cancelling device is not
  enough. If space is freed before that device opens again, another device that never saw the
  cancellation accepts the cancelled write when it reaches the feed. So a cancellation KyIdentity
  refuses for space is recorded from KyIdentity's **cancellation reserve**, a follow-up
  KyIdentity change (§9.1 row 4, KyIdentity #475). The reserve covers the byte limit **and** the
  count limits: appends that only record a cancellation may pass the account's byte limit, and
  the org and instance budgets, by a fixed amount, and the live-pin and device-row counts never
  refuse an append, so a claim passes them whatever they hold and cannot grow them (a claim adds
  no pin or device row; a body naming one is `400`). The tiers, which the record key signs with
  the append:
  1. `evidence`, up to 4 MiB past the limit: the evidence alone, every slot unchanged, or the
     vault's hold when a cap stops the evidence.
  2. `hold`, a further 2 × (2 MiB + 8 KiB) kept for one entry: when the first tier is spent,
     one entry that holds every vault of the account. The cancelling vault is held at the head
     this open verified, as an ordinary publish would record it; every other vault keeps its
     recorded heads. Each hold refuses its vault's cancelled writes, so no later cancellation
     needs space, and this tier always takes the entry. Every vault is then read-only on every
     device until a reseed or the record reset.

  **The reserve is required.** Every KyIdentity seen-heads read names its tiers
  (`"reserve": ["evidence", "hold"]`). Against a KyIdentity whose reads do not, no vault opens
  (`reserve_missing`), with a message for the administrator, as for a missing `identity_origin`
  (§4.4): such a KyIdentity would refuse the claim, the cancellation would stay on the cancelling
  device, and another device opening after space is freed, before the cancelling device opens
  again, would accept the cancelled write. KyIdentity #475 is deployed before #315. If the
  reserve was spent on other content (only a holder of the record key can spend it), the claims
  get `409`, nothing is recorded and the cancelling device stays held as above.

  Evidence a device publishes later, when the cancelled write reaches the feed after its
  evidence append failed, follows the same rules: past a cap the vault's hold instead, from the
  reserve if the record is full, never neither.

  Tests:
  - vaulttest `full/reserve-records-the-evidence-two-devices` and
    `full/past-the-evidence-reserve-every-vault-is-held`: a second device is served the
    cancelled write after space is freed and refuses it.
  - Count limits, two devices: the account's live pins (64), device rows (256) and bytes are
    all used up; device A cancels a write and records the evidence from the reserve; capacity
    is freed; device B is served the cancelled write and refuses it. The counts never refuse an
    append, so the server half is KyIdentity `TestSeenHeadsReserveCoversTheCountLimits` (each
    count full: an ordinary append refused for the bytes, both tiers accepted, no pin or device
    row added) and the device half is `full/reserve-records-the-evidence-two-devices`, whose
    `409` is the same whichever limit is full.
  - vaulttest `full/without-the-reserve-no-device-opens`: a KyIdentity without the reserve;
    device B opens after capacity is freed and before device A opens again, and refuses
    (`reserve_missing`), as A does.
  - vaulttest `full/reserve-spent-the-cancelling-device-stays-held` and
    `evidence/pending-past-the-cap-holds-the-vault`.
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
- **Seen-heads witness (row 5, after launch).** A second instance of the unchanged
  `vault-witness` binary, with its own key, database, marker and host (§6.1). Its publisher is
  KyIdentity's seen-heads key. It is not deployed at launch (decision 7).
- **Read rule.** All of these must pass, or the device refuses:
  1. Fetch every entry from the device's record pin (or from the current log's start) to the
     head.
  2. For each entry, check the digest against its link, the hash continuity, the signature,
     and the decryption.
  3. The **floor rule** between each entry and the one before it: every vault slot is kept,
     with the same heads or later ones. A slot whose log changed must carry `via`. Every
     evidence item is kept.
  4. *(Row 5.)* A fresh seen-heads witness checkpoint names exactly the head. When the witness
     is ahead, re-read twice, then refuse.
- **Launch read rule (no seen-heads witness).** Steps 1–3 apply unchanged; step 4 does not.
  - **Freshness is a live read, and nothing more.** The record counts as read fresh only when
    this open fetched it from KyIdentity's authenticated GET (bearer token and device
    signature over TLS) and steps 1–3 passed on that answer. A copy cached from an earlier
    open, or an answer from any other origin, is never used. No signature attests the time
    of the read: the per-entry receipt signatures prove only that KyIdentity accepted each
    entry once, so the device does not rely on them for freshness.
  - **The record pin is the only check on KyIdentity.** The device stores its record pin
    after each verified read and append. A served head older than the pin, a fork from it, or
    a gap in the entries after it (`410 seen_heads_gap`, `404 log_not_found`) is refused with
    "Can't check this workspace against your other devices". A device with no record pin
    accepts whatever head KyIdentity serves. That, and a rollback to a point at or after a
    device's pin, is the launch residual (§1).
  - **An announced KyIdentity restore.** A device whose record pin is past the restored head
    refuses, as above. The honest-restore runbook (row 9) announces the restore, and the user
    then re-checks the device with the account's other devices: the device drops only its
    record pin, keeps every local vault floor and its cancelled lists, verifies the record
    from the current log's start, and appends its slots and evidence again (§4.4). It still
    refuses any feed older than its own floors.
  - `seen_restored_ms` is written as 0 until row 5. Receipts are not forwarded anywhere.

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

0. Read the record fresh (§4.2: the read rule after row 5, the launch read rule before). If it
   cannot be read fresh, stop: the vault stays closed (below).
1. `CheckFeed` passes and yields head H. Its floors are the local pin and the record slot
   (§4.3), and its cancelled evidence is the device's own cancelled list **plus** the record
   head's evidence items for the vault (below).
2. If the verified record already holds H (or a head whose feed holds H), go to 4.
3. Otherwise, append an entry with H. After row 5, forward the receipt and wait for a
   seen-heads checkpoint naming it. At launch (the **launch publish rule**), the append counts
   only when a fresh re-read, verified from the device's record pin, holds H; KyIdentity's PUT
   answer alone is not enough. On a 412, re-read, verify and run §4.3 again, at most 3 times.
   A lost response is handled by re-reading: if the record now holds H, the append is done.
4. Save the local pin, then show the files.

**When the record is unavailable, the vault stays closed.** This covers every open, including
one where the served head equals the device's local pin and that pin was recorded. There is no
equal-pin exception: a device cannot tell, without the record, whether another device of the
account recorded a newer head that KyDrive and the feed witness have since lost together.

- If step 0 cannot read the record (KyIdentity unreachable or erroring, no access token, or
  after row 5 no seen-heads checkpoint), the device shows nothing and says "Can't check this
  workspace against your other devices right now. Try again shortly." A record that is read
  but fails verification (a gap, a head older than the record pin, a bad entry) is refused
  with "Can't check this workspace against your other devices", as in §4.2.
- If step 3 fails, the device shows nothing newer than its last recorded head and says "Can't
  record this workspace for your other devices right now. Try again shortly." The vault stays
  closed.
- A stored write intent keeps its hold either way; reconciliation waits for the record.
- The one exception is unchanged: in the session that wrote it, a device shows its own
  just-written head marked "Not yet recorded for your other devices", with further writes held
  (r2 row 1). It is not pinned, and the next open follows step 0.
- A missing `identity_origin` in `/api/vault/config` (no KySignOn, `KY_KYSIGNON_ISSUER` unset)
  is a configuration error, not an outage. No device can read the record, so no vault opens,
  even at an equal pin or in an already-open session. The device says, for administrators:
  "Encrypted workspaces can't open on this server: single sign-on is not configured
  (identity_origin is missing from /api/vault/config), so workspaces can't be checked against
  your other devices. Tell your administrator to set up single sign-on (KY_KYSIGNON_ISSUER)."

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
  Delete the intent only once the record holds H by step 3's rule: a seen-heads checkpoint
  names an entry that holds H (row 5), or at launch a fresh verified re-read holds H.
- Otherwise, call `POST /api/vaults/{id}/intents/{intent_id}/cancel`. In one transaction,
  KyDrive answers `committed H` if the write committed, or records `cancelled` and answers that.
  A later write carrying a cancelled `intent_id` is refused in its commit transaction. Repeating
  the call returns the same answer. Outcomes are kept 30 days (wire contract above).
  - On `committed H`: read the feed again and publish H as above.
  - On `cancelled`, if the verified feed does not hold H: add the intent's evidence to the
    device's **cancelled list**, then publish it to the record (below), then delete the
    intent. The evidence is H and the digests of the entry records the write carried
    (`FeedEntry.Record`, which is position-independent).
    The entry is then never sent again, under any intent: its record is listed, so a feed holding it is
    refused. One more try needs a newly signed entry (a file is sealed anew).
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
- The cap is 4096 cancelled records per vault per device. Every write KyDrive refuses is
  cancelled with evidence, a 409 included, because a refusal or a taken feed position is not
  proof that it can never land, so the cap is sized for about 2048 ordinary conflicts per
  vault.
  - A cancellation that would exceed the cap is not recorded and the intent is kept, so the
    vault stays held.
  - The device shows "This workspace has too many cancelled changes, so it is read-only. To
    keep working, a manager must move its files to a new workspace; this one stays read-only.
    Moving a workspace's files for this reason works only once per account: afterwards all its
    workspaces share about 768 more cancelled changes. Keep this browser's data until then"
    and the manager reseeds it (§5.3), once per account (§4.4 "Caps").
  - The vault stays readable and read-only: the device shows its files and refuses every
    write. The intent, the list and the evidence are kept, because the old vault stays
    read-only after the reseed (§5.3).
- A damaged or unreadable list closes the vault, as damaged pins do.
- A cleared profile loses its local list, but not the evidence it already published to the
  record (below). A cancellation whose evidence was not yet published is the same residual as
  a cleared intent (below).

**Shared cancellation evidence.** The local list protects only the device that cancelled. The
account's other devices learn the evidence from the seen-heads record, which carries it in
every entry's evidence section (§4.2).

- **Publishing.** Holding the per-vault lock, after the local list is saved and before the
  intent is deleted, the device appends a record entry whose evidence section adds H and every
  record digest of the write. It keeps every slot and every existing item. The entry counts by
  §4.4 step 3's rule. Until it counts, the intent stays and the vault stays held. A 412 is
  handled as in step 3; an unavailable record keeps the hold.
- **Authenticity.** Items are inside the sealed entry, signed by the account key, so neither
  KyIdentity nor KyDrive can add, change or read them. The floor rule (§4.2 step 3) makes
  every item permanent: an entry that drops one is refused, across rollovers and rotations.
- **Caps.** At most 4096 items per vault, matching the local list, and 5,632 per account,
  lifetime. A cancellation that would exceed either cap is not recorded, the intent is kept,
  and the vault stays held, readable and read-only as above.
  - **The hold.** Such a cancellation, or one the local list's cap stops, is never replaced
    by the head alone: another device, with neither the intent nor the evidence, would then
    accept the write if it landed later. The device records the vault's hold in its slot
    instead (§4.2), with the feed head it verified. The hold is one fixed byte per slot, so
    setting it never meets a cap. Every device then shows the vault only at the held head,
    read-only, and refuses any other feed, the cancelled write's included, at any position
    (`ErrFeedPastHold`). The floor rule keeps the hold in every later entry. Only the reseed
    (§5.3), whose new vault starts with an unheld slot while the old vault stays held, or the
    record reset (K1 to K4, below) ends it; how a reset log carries holds is part of the same
    spec decision as its evidence.
  - Past the vault cap (`ErrTooManyCancelled`) the recovery is a reseed (§5.3), **once per
    account**. The full vault's 4,096 items stay in the account's 5,632 for its lifetime, so
    every vault of the account, the reseeded one included, then shares the remaining 1,536
    items: about 768 refused writes at two items each. A second vault can never reach its own
    cap, and the next cap reached is the account's, which has no recovery at launch (below).
    The read-only messages say so: the too-many-cancelled message above, and the held
    vault's, which adds "If it reached its limit of cancelled changes, that works only once
    per account."
  - Past the account cap (`ErrAccountTooManyCancelled`) a reseed does not help: the floor
    rule keeps every item, so the new vault's first cancellation is refused too. The device
    says "This account has too many cancelled changes across its encrypted workspaces, so this
    workspace is read-only. Moving its files to a new workspace won't help. Keep this device's
    data and tell your administrator." Vaults that need no new cancellation keep working.
  - **Known limitation:** the account cap has no recovery at launch. The planned fix is the
    owner's record reset (KyIdentity `docs/SEEN-HEADS.md`, "Reset") with KyDrive items K1 to
    K4 of KyIdentity #473's spec (§7.5, §11): starting a log above 0, routing the reset's
    `410`/`404` answers, and keeping the generation floor across it. Which evidence a reset log
    carries, so reseeded vaults stay refused, needs a spec decision first. kydrive-server #319
    implements K1 to K4 and K7, following #473 §7.5 step 6 literally for that evidence (each
    device puts back its own as it opens each vault; the council is asked to confirm), and
    `docs/VAULT-INTEGRATION.md` gives the operator procedure.
- **Checking.** Every device, on every open, passes the record head's items for the vault to
  `CheckFeed` together with its own list (§4.4 step 1). This happens before it publishes a
  head (step 3) and before it shows one (step 4). A feed holding a listed head or record, at
  any position, is refused.
- **Order with the local list.** The local list is written first, so a device never deletes
  an intent whose evidence exists nowhere. A record item that the local list lacks (another
  device cancelled) is not copied into the local list. Once a device has pinned an entry that
  holds the item, every entry it accepts later holds it too, by the floor rule.
- **Other accounts.** Evidence is per account. A member of the vault in another account does
  not see it; that is the existing gossip residual (§1).

**Late commit after a clear.** On every `CheckFeed`, a served feed is refused if it holds a head
on the device's cancelled list or in the record's evidence for the vault, or an entry whose
record digest is on either, at any position. Only a KyDrive breaking its cancel contract can
produce that.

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
- *(row 5)* the seen-heads witness checkpoint's `restored_ms` is newer than the head entry's
  `seen_restored_ms`. That means no device has re-anchored the chain since the witness's own
  restore.

After row 5, a device with a record pin re-anchors after such a restore: it checks the chain
against its pin and appends an entry carrying the new `seen_restored_ms`. At launch there is no
witness restore stamp, so only the first two conditions apply. A device with no local floor and
a slot in the record opens without the reduced-assurance prompt, trusting the head KyIdentity
serves; that is the launch residual (§1).

In reduced assurance the device shows: "There is no earlier record of this workspace to compare with yet,
so we can't check whether these are the newest files. From now on this browser will notice if older ones
are shown. This is normal the first time you open a workspace in this browser, or after its data was
cleared." The choices are **Open** and **Cancel**, per vault and per device. The same rule replaces a
first open with no record.

**No vault is spared the question,** a new account's first one neither. That an account has no key, that
its record is empty (KyDrive relays it, and an empty answer carries no signature) and that a workspace has
no vault or files are all only the server's word, and a page makes a new vault whenever it hears so.

A vault that this page made during this visit is asked about in other words, as long as it is as it was
made: one membership record, this account's, an empty feed, nothing held or unrecorded. The page says "Your
new encrypted workspace is ready. It is empty. If you expected files here, don't continue and tell your
administrator" (Krotri support in a Krotri build), with **Start** and **Cancel**, which do what Open and
Cancel do. That choice is the page's own and only picks the words; after a reload the ordinary ones stand
there.

Until the first check of a vault it created has passed, the page refuses another vault for that
workspace, and that vault for another workspace.

**Which vault belongs to a workspace** is only the server's word too, so the browser remembers it
(`kydrive-vault-workspace:<user>:<workspace>`), from the moment the files are shown: after a check that asks
nothing, or after Open or Start. Cancel keeps nothing. From then on the page refuses, before it opens or
creates anything:

- another vault in that workspace, and that vault in another workspace;
- no vault: the page makes no new one by itself;
- a workspace shown as not encrypted, whatever the page has heard about encryption on this server. It never
  shows the readable view there. Shared with me opens and offers nothing of such a workspace, and no readable
  file is copied or moved into it.

When it refuses, the page reads the list of workspaces once more by itself, once per chosen workspace.

The way out is for managers, by their own choice, and only for the first two answers about the workspace
itself (another vault, or none): they type the workspace's name. What they accept is the one vault they were
shown, for as long as the page is unlocked, or one attempt to make a new one; if the server shows something
else by then, they are asked again. A vault known in another workspace is refused without a question. The remembered vault stays until the files of the other one
were shown, so a server that then calls the workspace readable is still refused. It then moves to an entry
that nothing reads (`kydrive-vault-workspace-was:…`). Nothing is deleted on the server. A wipe removes both, and a tab still open then keeps nothing
anew and shows no files.

What this doesn't do:

- It begins with the first opening in each browser. Before that, and after the browser's data was cleared,
  the question above is all there is.
- Who is a manager of a workspace that can't be opened is the server's word. The name to type and the words
  are for the person, not against the server.
- Other members have no way out in the page. If a vault is really lost, a manager starts a new one, and
  every other browser that knew the old one has to clear this site's data and be linked again (a self-hosted
  account needs its recovery key for that).

A device that has a local floor uses it in every case. If the record (or, after row 5, its
witness) is unavailable, the vault stays closed (§4.4).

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
    window against the device clock, at most 5 minutes old and 2 minutes ahead) names exactly `Lost`, has the **same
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

### 5.4 Release of a workspace that stays closed (hosted)

On a hosted server a restored workspace is closed for reading until a device has shown that nothing is
lost, or has given back what was. If no browser saw the later changes of the members, no device can:
the witness names a head that nobody holds, and the workspace would stay closed for good. A
**release** lets one manager save the files of the restored state, so that they can go into a new
workspace with new keys. It opens nothing for anybody else and repairs nothing.

**Who opens it.** KyDrive's staff, after an administrator of the organisation has confirmed the
person, and after staff have told the organisation's administrators (fixed text in `docs/RESTORE.md`,
no names of files or folders). The route takes one workspace, one person, the administrator's KyIdentity
subject, a reason, the end that the notice names, and the word that the administrators were told, or that there is
none but the person themselves (refused if another administrator confirmed). It needs an administrator of the
staff organisation and a confirmation at KyIdentity from the last five minutes. All of these must hold:

- KyIdentity says **now**, in a complete answer: the organisation is active and not held after a
  restore, the named administrator is active and an administrator of this organisation, and the person is active and
  may open KyDrive. No answer, a missing or an unknown field means no release. KyDrive's own restored
  list of administrators counts for nothing.
- In KyDrive's data the workspace is closed, and the person has access to it and is a manager of it.

There is one open release per workspace. It ends at the time given, at most 24 hours after it
opened, by the database's clock, when staff
revoke it, with the next restore, and as soon as the workspace's restore marks change (somebody repaired it).
The audit entries hold IDs only; the reason stays in the release's row, which goes 90 days after the
end, or with the person or the organisation.

**What it opens.** Two routes, for a browser of that person's only:

| Route | Answer |
|---|---|
| `GET /api/vaults/{id}/release` | whether a release is open and until when; another manager of the workspace hears that too, with the person's ID |
| `GET /api/vaults/{id}/release/files/{file}/versions/{revision}` | one version's ciphertext and manifest |

The records and the feed come through the routes that serve a closed workspace's managers already. Every other
route keeps refusing, for that person too: the ordinary version routes, the tree, editors, relays, links and linked
devices. Nothing can be written.

**Checked on every request.** KyDrive's own conditions each time. KyIdentity's answer for the person
is reused for at most 5 seconds, counted from when the question was **sent**; requests at the same time share
one question. An answer counts for the release it was asked for only: an old "no" never ends a new release. The administrator is asked about when the release opens, not again.

- A loss that a check sees (no access, no longer a manager, a complete "no" from KyIdentity) **ends the
  release for good**. The end is stored in the database, so it holds on every replica.
- An error, a timeout or an incomplete answer **pauses** it: 503 `release_paused`, no content. The
  same goes for KyDrive's own database, and for a cell or organisation that KyDrive serves nothing for at the moment.
- An answer under way is **cut**. Before each piece of at most 32 KiB the server checks again if
  the last check is older than a second, or KyIdentity's answer is used up. If the check fails or can't be
  made, the connection is closed without the rest. The piece being sent, and what buffers and proxies
  hold, can still arrive. The browser never takes a short file for a whole one (each is verified to its end).

**What the browser accepts.** The release page opens the workspace in an object of its own that can
read and nothing else, after the person has read the warning and confirmed it. It checks every signature, hash and
chain as the ordinary page does. The one difference: the served members and feed may be **older** than what this
browser, the account's record or the witness knows. A contradiction is still refused:

- the same log and sequence with another hash, against a pin, the record or the witness's checkpoint;
- records this browser still holds that the served ones don't lead to;
- a feed that names a cancelled write;
- a witness that knows **less** than what is served, of the members or of any epoch of the feed: a release is for data that is behind the witness, never
  ahead of it.

A release asks for no fresh checkpoint, as nothing is written, and the checkpoint only says how far behind
the served state is.

Nothing of it is stored: no pin, floor, record entry, receipt or key. The ordinary page refuses the workspace
afterwards as before.

**Limits, accepted:**

- If the administrator confirms the wrong person, that person can read what they could read at the time of the
  backup.
- Somebody who was removed as a manager after the backup is a manager in the restored data. Nothing in KyDrive shows
  the removal; the administrator's confirmation is what stands against it.
- A dishonest server can claim a release and show an old state to somebody who already had access to it.
- A witness checkpoint names one head. If it is further than the served state, the browser can't tell from it alone whether
  that history leads through the served state, unless it holds the records between.
- A browser compares the served feed with the one it kept only if it still has that one, the records of the members
  it was checked with, and the keys of those who signed a restart in it. Without them only the pin, the record and the witness's checkpoint stand against a fork.
- The person needs their own key. Without it nothing can be read.
- KyDrive sends no notice and can't prove that one went out. That the administrators were told, or that there is no
  other, is the word of the staff member, kept in the audit entry with their ID and the time, without addresses.

**Afterwards.** The page says before it starts that the files will lie unencrypted on this computer, how much space they
need, that only the newest versions come along, and that old links won't work. It lists what couldn't be saved. The
manager then makes a new workspace, picks its members and adds the files. The old workspace stays
stored, closed, and counts towards the storage until the organisation is deleted.

## 6. Deployment and detection

### 6.1 Deployment contract (private runbook, drilled on staging)

- **At launch there is one witness, the feed witness** (decision 7). Its marker sits on a
  volume its snapshots exclude, and there is no `SameFilesystem` warning at startup.
- **Seen-heads witness host (row 5, after launch).** It will run on a host separate from the
  feed witness and from the cell, with a different backup set and snapshot policy, and its
  marker on a volume its snapshots exclude (decision 2).
- **Connections.** Clients reach the feed witness, and KyIdentity's seen-heads routes, over
  TLS 1.3; the feed witness with pinned keys. After row 5, the seen-heads witness the same way.
- **Availability target.** The feed witness and KyIdentity's seen-heads routes: 99.9 % monthly
  each, measured by the fleet monitor. If KyIdentity's seen-heads routes are down, **every
  vault stays closed on every device**, including opens where the served head equals the local
  pin (§4.4). That is a real new dependency, accepted for the guarantee (decisions 3 and 7).
- **Drill** on `staging.krotri.app`, with two profiles of one account and a second account,
  recorded as dated private evidence. It covers:
  - a KyDrive restore with a notice, and one without;
  - KyDrive and the feed witness restored together, with the second profile holding a newer
    recorded head;
  - a KyIdentity outage, including a profile whose local pin equals the served head: both
    stay closed;
  - an announced KyIdentity restore: a profile with a record pin refuses, and re-checks with
    the account's other devices per the runbook (§4.2);
  - a write cancelled on one profile: both profiles refuse a feed that holds it;
  - a backup that predates a restart;
  - the time to recover for each case.

  The cases that need the seen-heads witness (KyIdentity and the seen-heads witness restored
  together, a seen-heads witness outage, re-anchoring after a witness restore) move to row 5's
  drill.
- **Residual.** Shared administration of KyDrive, the feed witness and KyIdentity by one
  operator remains (and of the seen-heads witness after row 5). It is a stated residual, not an
  independent failure domain.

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
| A web page showing the always-on **"Code not verified: you're trusting Krotri's servers for this page."** | Honest restores and a rolled-back feed witness (R1, R3–R6). R8 (KyIdentity rolled back) only for a device with a record pin until row 5 (§1). **Not** a malicious KyDrive (R2, R7), which can serve code without these checks |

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
  - **record:** a stale or replayed record, an intermediate entry that drops a floor or an
    evidence item, a fork against the local pin, a 412 race, an outage with and without a
    floor (both closed), reduced assurance, a rollover, a gap in a compacted log, a write
    intent at each crash point, a cancelled intent, cancellation evidence published and
    checked across two devices; each record case in the launch configuration (no seen-heads
    witness) and, from row 5, with the witness;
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
| `web/` | Publish before display; the per-vault Web Lock and per-intent keys, reconciliation, the lifetime cancelled list (H and record digests, cap 4096) and the "Not yet recorded" marker; reduced assurance; notice-gated acceptance; the discard path; per-device acknowledgements |
| `cmd/vault-witness` | None (a second instance, row 5, after launch) |
| KyIdentity (separate PR) | Seen-heads GET/PUT with an exact `If-Match`, paging, per-device needed positions, and compaction only past every linked device's needed position, and the publisher key. Entries stay opaque, so the evidence section needs no route or format change; only the size limits are re-checked (§4.2) |
| Ops (private) | The offline restore key, the notice tool, the drill, and alerts at launch; the second witness host with row 5 |
| Docs | `VAULT-INTEGRATION.md` runbook step 3 (notices), `ASSURANCE-CASE.md` (§7 rows, residuals, metadata), the rollback design's residuals, `CHANGELOG.md`, and the owning AGENTS files |

### 9.1 Build rows (status 18 Dec)

| Row | Scope | PR | Status | Change still needed from the 18 Dec revision |
|---|---|---|---|---|
| 1 | Server write intents, outcome table, cancel route (§4.4) | #310 | Merged | None |
| 2 | Client floors, seen-heads record, restore notices (`pkg/vaultclient`) | #309 | Merged | Yes, as row 2b |
| 2b | Follow-up to rows 2 and 6 for this revision | new | Not started | See below |
| 3 | Server restore notices, epoch caps, restart reports (§5) | #311 | Merged | None |
| 4 | KyIdentity seen-heads routes, record key, pins, compaction | KyIdentity #468 | Merged | No route or format change. Two full logs at the largest buckets (256 slots, 5632 items) are 468,513,056 bytes against the 512 MiB per-account quota, which stays until KyIdentity #473 ships; the 2 MiB entry limit is unchanged (§4.2 "Quota at launch"). The cancellation reserve (§4.2 "A full record and a cancellation") is a follow-up KyIdentity change (#475): an optional signed `reserve` field on the append, the tiers named on every read, and no count limit on an append |
| 5 | Seen-heads witness deployment and its client checks | — | **After launch** (decision 7) | Its rollout seeds the witness from the record's head at that time; its drill takes the cases §6.1 moves |
| 6 | `vaulttest` conformance suite (§8) | #313 | Merged | Yes, as row 2b |
| 7 | Web client (§4.4, §4.5, §5) | #315 | Open | Yes, see below |
| 8 | Divergence self-check (§6.2) | #314 | Open | None: it reads only the feed witness |
| 9 | Full runbook, assurance case and residual docs | — | Not started | The launch residual (§1), the KyIdentity restore step (§4.2) and the §6.1 drill |

**Row 2b** (`pkg/vaultclient` and `vaulttest`, on top of #309 and #313):

- *Launch read (2(b) of the 18 Dec review).* `VerifySeen` refuses a `SeenRead` with no
  witness key today. Add the launch mode: with no witness configured, it runs steps 1–3 only,
  and `SeenRecord` reports that the head was not witnessed. The caller supplies only an answer
  it fetched in this open.
- *Equal-pin open.* The `Reference` device opens a vault whose served head equals its recorded
  pin while the record is unavailable (scenario `publish/outage-with-the-recorded-head`). It
  must stay closed instead, and the scenario's expected outcome changes to `unrecorded`.
- *Evidence (2(a)).* `SeenEntry` encoding version 2 with the evidence section and its bucket;
  `CheckSeenFloors` keeps every item; `SeenRecord.Append` and `Rotate` carry the items;
  `SeenRecord` exposes the items for a vault; `FeedCheck` takes the record's items beside
  `Cancelled`; the `Reference` device publishes evidence before deleting an intent and holds
  the vault until it counts. `vaulttest/forge.go` and `TestForgeMatchesWriter` follow the new
  encoding.
- *Two devices.* `Scenario` holds one device today. Add a second device (its own `Config.Device`
  and stored state, with each step naming the device that starts), bump `FixturesVersion`,
  and run every record scenario in the launch configuration as well as with a witness.

**Row 7** (#315, open):

- It uses the record only when the seen-heads witness is configured, and otherwise runs
  without it. At launch it must read the record from KyIdentity with no witness configured,
  and keep every vault closed when the record cannot be read, including the equal-pin case.
- That needs the KyIdentity access path for the page, still undecided on that PR: without it,
  every vault stays closed under this rule.
- It adopts row 2b's evidence publishing and checking through the WebAssembly adapter, and
  runs the two-device scenarios in the browser suite.

## 10. Required tests

- **Record (launch configuration and, from row 5, with the witness):**
  - KyIdentity serves a head older than a device's record pin: refused;
  - an intermediate entry drops a floor and a later one restores it: refused, including on a
    fresh device;
  - an intermediate entry drops an evidence item and a later one restores it: refused;
  - a bad digest, signature, account or vault: refused, never ignored;
  - a rollover: accepted, and a forged rollover refused;
  - an exact `If-Match`, a lost PUT response, and three 412s;
  - an announced KyIdentity restore: a device with a record pin refuses, and after the
    re-check keeps its own floors.
- **Record, row 5 only:**
  - KyIdentity replays an older entry, so the witness head does not match: refused;
  - KyIdentity and the seen-heads witness restored, with no local floor: reduced assurance;
  - after a pinned device re-anchors: normal open.
- **Shared cancellation evidence (two-device conformance, `vaulttest`):**
  - devices A and B of one account have both recorded head H0. A cancels a write (KyDrive
    answers `cancelled`) and publishes the evidence. KyDrive then places the cancelled write
    in the feed and the feed witness names it. A refuses from its local list; B, which never
    saw the write, refuses from the record's evidence. Neither publishes nor shows it, and
    neither pins it;
  - the same with the records replayed at a later position (a different H): both refuse;
  - the record unavailable when A's cancel answer arrives: A keeps the intent and the hold,
    and deletes it only once the evidence counts;
  - B with a cleared profile and no floor: refuses from the record's evidence.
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
  - a lost PUT, a stalled witness (row 5), and A and B opening at once, at each step of §4.4.
    B never shows a head the record does not hold;
  - a device's own write before publication: marker shown, next write held;
  - an outage with an equal recorded pin and without one: both closed;
  - **joint rollback during a record outage (two devices):** A and B both record head H1; A
    then records H2. KyDrive and the feed witness are rolled back together to H1, and the
    record is unavailable. B, whose local pin equals the served head H1, stays closed. When the
    record returns, B refuses H1 against A's slot (`rolled_back`).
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
- **Release of a closed workspace (§5.4):**
  - every class of route stays closed for the released person, their linked devices, and others;
  - refused without KyIdentity's complete and good answer, for the administrator and for the person;
  - ended by staff, by time, by a lost role, by a complete "no", by a changed mark and by a restore;
    paused by an error; the 5 seconds count from the question;
  - ended or paused in the middle of a download: the connection is cut;
  - in the browser: a fork is refused, an older state is not; nothing is kept; the ordinary page still refuses.
- **Self-check:** a restore to epoch E while the witness knows E+1; a missing checkpoint; a poll
  failure; no per-vault labels.
- **Mutation checks:** removing any floor check, the floor rule, the evidence check, the
  record read on an equal-pin open, or the notice binding fails a test; from row 5, so does
  removing the record witness check.
- **KyIdentity:** paging; account isolation; retention; account deletion removes the logs.
- **Native:** §8 through real storage. **Drill:** §6.1, recorded as evidence.

## 11. Decisions (owner, 17 and 18 Dec; 8: 30 Dec)

1. **Web launch claim:** the hosted web app claims the second row of §7 only, protection
   against honest restores, until the Krotri Verify envelope ships. This is recorded in
   `docs/agents/user-preferences.md`.
2. **Seen-heads witness:** a separate small VM, at another provider or location from the feed
   witness, with its own backups. The exact host is proposed before anything is created.
   Deferred to after launch by decision 7.
3. **Vault closed when the record cannot be written:** yes (§4.4), with a 99.9 % availability
   target. The 18 Dec review applies the same choice to reads: a vault also stays closed when
   the record cannot be read fresh, with no equal-pin exception (§4.4). The two rules agree:
   both prefer a closed vault to an unchecked one. The new reach is that a KyIdentity outage
   now closes every vault, including read-only opens at an unchanged head, so the 99.9 %
   target covers KyIdentity's seen-heads reads too (§6.1).
4. **Operator restore key:** a new key, escrowed separately from the witness key.
5. **Lifetime cap of 256 epochs and reseed:** yes (§5.3).
6. **Member gossip:** after launch.
7. **Launch without the seen-heads witness (18 Dec):** row 5 moves to after launch. The
   accepted residual at launch is one feed witness plus the honest-restore runbook: an
   unannounced KyIdentity rollback, from an accidental restore or tampering, is not detected
   for devices with no local floor (new devices and cleared browsers). The worst case is that
   such a device accepts an older vault state, such as an older member list, until it is
   noticed (§1). At launch the client reads the record live from KyIdentity and checks it
   against its record pin only (§4.2 "Launch read rule").
8. **Release of a closed workspace (30 Dec, §5.4):** staff may open one after the organisation's administrator
   confirmed the person. At launch the manager saves the files and makes the new workspace by hand. Copying
   inside the browser and deleting the old workspace come after launch.

## Trust boundary

- **KyIdentity** holds sealed, fixed-size entries per account. It sees the account, the times
  of appends, sequence numbers, and bucket changes (a coarse vault count). These are metadata
  in the assurance case, as is the evidence-section bucket (a coarse count of cancellations).
  It can withhold or replay entries. At launch nothing but a device's record pin detects a
  replay (§1); after row 5, replay fails the seen-heads witness check unless that witness is
  rolled back too. It cannot read, add or remove cancellation evidence.
- **The seen-heads witness** (row 5, after launch) holds an opaque head per account log, plus
  its update cadence. It is the existing binary.
- **The operator restore key** is offline. A notice opens only the routine acceptance UI, for
  one vault and one epoch; a manager's signature is still required.
- **KyDrive** stores notices (it can withhold, not forge) and exports four unlabelled
  aggregate metrics, read only by the monitor. There is no new per-vault route.
- **Web pages** served by KyDrive are trusted only as §7 states.
- **No change** to the feed witness binary or checkpoint bytes. `FeedRestart` gains a v2
  domain with `Notice`.
