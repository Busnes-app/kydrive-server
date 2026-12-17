# Vault rollback protection: launch closure

Status: design, revision 2 (17 Dec 2026), after council round 1. Nothing here is built yet.
Council ruling: the cross-device record (§4) blocks the hosted web launch.

This design covers the launch item "Drive rollback protection". A server that is malicious,
or restored from a backup, must not silently serve an older encrypted tree or file version to
a client that has already seen a newer one. Most of this is already built:

- membership pins and the witness marker came in #280 (the
  [witness rollback design](2026-12-06-vault-witness-rollback.md));
- the feed log came in #301, merged 16 Dec (section "Tree and file rollback: the feed log" of
  the same design).

This document does not redesign that work. It maps the launch item to the built mechanisms
(§2), names what is still open (§3), and designs the remaining pieces (§4–§8).

## Changes since r1

| r1 finding | Change |
|---|---|
| 1 KyIdentity can replay an older record | The record is now a hash chain whose head is checked by a second witness instance (§4.2). To serve a stale record, KyIdentity and that witness must both be rolled back. An honest witness restore is stamped, and a device with no local pin then enters an explicit reduced-assurance state (§4.5). The signing key comes from the device's own unlocked identity, not from KyIdentity (§4.1). An invalid record is refused, never ignored. |
| 2 Silent fallback on failed writes | A pending publish is stored durably, together with the local pin. Writes pause, with a banner, when a publish is still pending after 2 minutes. A device with no local pin refuses to open while the record is unavailable (§4.4). |
| 3 Taking the higher head erases fork evidence | There is no "max" merge any more. Every floor (the local pin and the record's head) must be in the served history on its own, or be covered by a verified restart. The same position with a different hash is a fork and is refused. A new entry is written only from a head that has passed both checks (§4.3). |
| 4 The web code-delivery boundary | §7 states the guarantee per delivery state: Verified by Krotri Verify, "Code not verified", and native. The claim against a malicious Drive holds only for verified or native code. Owner question 2. |
| 5 Restore acceptance can bless an attacker's gap | A routine acceptance now needs an operator `RestoreNotice` signed with an offline key (§5.1). Without one, a manager can still discard changes, but only through a separate path with step-up sign-in, the exact range shown, and an audit entry at KyIdentity. Every device whose floor a restart lowers shows a blocking notice and needs the user's acknowledgement (§5.2). |
| 6 A manager's later-epoch pin is not covered | The epoch a restart starts is now chosen above every one of the manager's floors, within the 64-epoch limit. `SignFeedRestart` takes a list of floors. The limit case is defined (§5.3). |
| 7 The monitor misses a later witnessed epoch | The monitor runs the client's own all-epoch and `NextUnknown` check inside KyDrive and exports aggregate counts. There is no per-vault ops route any more (§6). |
| 8 Metadata claims were too broad | The record is padded to buckets. The trust boundary lists the metadata that is exposed. The ops route is removed. |
| 9 The first-open copy overstated assurance | The wording now says there is no earlier state to compare with (§4.5). |
| 10 The native fixture does not cover the record | Native clients must also pass record scenarios through their real storage and request layer (§8). |
| 11 The key and compare-and-swap contract was vague | The exact keys are named (§4.1). Writes use an exact `If-Match` on the previous link (§4.2). Devices check that each entry keeps every vault floor of the one before it. |

## 1. Threat model

| # | Event | Built protection | Open |
|---|---|---|---|
| R1 | KyDrive's database restored from a backup (honest) | The witness holds newer heads. Devices refuse, KyDrive fences writes, and a manager posts a restart | Operator evidence for restart (§5.1), drill (§6) |
| R2 | KyDrive malicious: withholds feed entries or serves an old tree or version | Pin + witness checkpoint + `NextUnknown`. A manifest is bound to its tree entry (`openBegin`) | Holds only where the client code is not served by KyDrive (§7) |
| R3 | Witness database restored or replaced | The marker refuses a silent start. `-restore` stamps `restored_ms`. Devices forward receipts | Marker volume evidence (§6) |
| R4 | KyDrive and the witness rolled back together | A device whose own pin is past the rollback refuses | Other devices of the same account (§4) |
| R5 | One account, several devices; device A saw N, device B saw M < N | None. Each device has only its own pin | §4 |
| R6 | New device, cleared browser profile, recovered account | `FirstOpen` + witness check | §4.5 |
| R7 | A manager, misled by a malicious KyDrive, accepts a "restored copy" | The manager signs, but nothing independent is required | §5 |
| R8 | KyIdentity restored, or malicious | None (the record is new) | §4.2 |
| R9 | A native client skips checks | Native hosted rollout is blocked (#286 §4.4) | §8 |

**Out of scope, stated as residuals:**

- KyDrive, the feed witness, KyIdentity and the seen-heads witness all rolled back or all
  malicious together, against a device that saw nothing newer;
- members of a vault who are different accounts (gossip between members comes after launch);
- web code that KyDrive serves and nothing verifies (§7).

## 2. Requirement → built mechanism (#280, #301)

| Requirement | Built | Code | Tests |
|---|---|---|---|
| Monotonic, signed tree head and epoch | Every statement, manifest and restart is a `vault.Link` in a hash chain. Each restart epoch is its own witness log anchored on the membership log. Epochs move only through a manager-signed `FeedRestart`. A link has an independent floor only once a device has forwarded its receipt | `internal/vault/feed.go` | `TestFeedLogVectors`, `TestFeedRestartSignature` |
| Per-file version counters bound to encrypted metadata | `Revision.Number` must be one past the file's last. The manifest is in the chain and binds the ciphertext digest. A downloaded manifest that differs from the tree's is refused | `pkg/vaultclient/tree.go`, `cmd/vault-browser/main_js.go` | `TestCheckFeedRefusesOlderTreeAndVersion` |
| Checks on every open and sync | `VaultSession.open()` checks membership only. `loadTree()` must run `CheckFeed` before files are shown, and the WebAssembly lists, signs and opens nothing while `Tree.Confirmed` is false | `pkg/vaultclient/feed.go`, `web/src/vault/client.ts` | as above |
| Highest seen, on the device | `kydrive-vault-head:` and `kydrive-vault-feed:<user>:<vault>` in browser storage, plus a `Session` floor. Damaged pins fail closed | `web/src/vault/client.ts` | `vault.test.tsx` |
| Fail closed | `ErrFeedRolledBack`, "These files are older than before" | `pkg/vaultclient/feed.go`, `EncryptedDrive.tsx` | `TestFeedRefusalsMatchTheWebVault` |
| Restore handling | Feed fence, manager restart, lossless confirm | `internal/drive/vault_feed.go` | `TestCheckFeed…Restore*` |
| Migration | Schema 52 fills epoch-0 links. The guarantee starts at the first witnessed head | `fillVaultFeedLinks` | `TestVaultFeedLinksOnSchema52Upgrade` |

## 3. Still open

- **O1:** the cross-device floor (§4). R4–R6, R8.
- **O2:** restore acceptance needs independent evidence and user-visible floor lowering (§5). R7.
- **O3:** deployment evidence and detection (§6). R1, R3.
- **O4:** the web code-delivery boundary, stated (§7). R2.
- **O5:** native conformance (§8). R9.

## 4. Cross-device seen-heads record

### 4.1 Keys and binding

- **Signing:** the account's vault signing key (`hybridsig`, `MemberKey.Signing`, from
  `pkg/vaultclient/session.go`), under the domain `kydrive-seen-heads-v1`.
- **Sealing:** age, to the account's vault recipient (`MemberKey.Recipient`). This is not the
  keyring's X-Wing handoff key or its app-scoped key-encryption key (KEK).
- **Trusted binding:** a device verifies the record with the public half of the identity it
  has unlocked itself (from the keyring on hosted, or from local storage). It never verifies
  with a key KyIdentity or KyDrive supplies, so a fresh device needs no new trust source.
- **Rotation:**
  - The log anchor includes the signing key's fingerprint.
  - When the key rotates, the old log's last entry, signed with the old key, names the new
    fingerprint, and the new log starts with the same vault floors.
  - After a recovery that lost the old key, continuity cannot be verified. The first open of
    each vault is then reduced assurance (§4.5), never silent.

### 4.2 The chain, held by KyIdentity and anchored on a second witness

- **Entry.** `SeenEntry{org, drive_user, device, vaults: {vault_id: {membership: Head, feed: Head,
  acks: [restart link hash]}}, successor?}`. It is signed, sealed and padded to the next size
  bucket of 16, 64, 256 or 1024 vaults.
- **Log.** Entries are `vault.Link`s, the existing link format. The anchor is
  `SHA-256("kydrive-seen-heads-v1" NUL org NUL drive_user NUL key fingerprint)`. Link `Record`
  is the SHA-256 of the sealed entry.
- **KyIdentity routes.** Both are authenticated like the other `/api/v1/drive/*` binding
  routes, by token plus device proof-of-possession. No KyIdentity request log records blob
  sizes.
  - `GET /api/v1/drive/seen-heads?after=<seq>` returns the links after `seq` and the latest
    sealed entry.
  - `PUT /api/v1/drive/seen-heads` takes `If-Match: <current head hash>`, and its body is the
    sealed entry plus its link. KyIdentity appends only when the link is exactly `current.seq+1`
    with `prev = current.hash`. Otherwise it answers 412. On success it returns a receipt signed
    by KyIdentity's **seen-heads publisher key**.
- **Witness.** A second instance of the existing `vault-witness` binary needs no code change.
  It runs with its own key, database and marker, and its publisher is KyIdentity's seen-heads
  key. Devices forward receipts to it exactly as they do feed receipts. Its key ships in the
  clients' configuration next to the feed witness key.
- **Read rule.** This mirrors `CheckFeed` rule 3.
  1. The device verifies the links from its own record pin, if it has one, to the head.
  2. A fresh checkpoint from the seen-heads witness must name exactly that head. When the
     witness is ahead, the device reads again, twice at most, and then refuses.
  3. The device checks each entry from its record pin onward. Every vault in entry n−1 must
     appear in entry n, either with the same heads or listing an ack for a restart that covers
     them. An entry that drops a floor is refused.
- **Result.** To serve a stale record, KyIdentity's database and the seen-heads witness must
  both be rolled back. To serve a stale feed, KyDrive and the feed witness must both be rolled
  back. An attack on a fresh device therefore needs all four.

### 4.3 Using the floors (fork-safe)

For each vault, the device's floors are its local pin and the record's head, for membership
and for the feed.

- `HistoryInput` and `CheckFeed` take `Pins []Head` in place of a single pin. **Each** floor must
  pass rule 1 on its own: the served history holds that exact `(log, sequence, hash)`, or a
  verified restart in the served feed covers it.
- Two floors in the same log at the same sequence with different hashes are a fork:
  `ErrFeedForked`, which shows the same refusal and a "two devices saw different histories"
  detail. Neither floor is preferred.
- Epoch order counts only through restarts in the served, verified feed. A floor in an epoch
  that the served restart chain does not reach is refused.
- Only after the check passes does the device have one confirmed head that holds every floor.
  It writes that head locally and appends it as the next entry. No function picks a winner
  between two heads.

### 4.4 Writes and outages

1. After `CheckFeed` passes, the device saves `{local pin, pending: head}` in one write
   (localStorage for the web, a single transaction for native), then shows the files.
2. Publishing happens in the background, coalesced to at most one append per 5 seconds per
   account. A publish counts only when the seen-heads witness checkpoint names the new link.
   On a 412 the device re-reads, re-verifies, re-runs §4.3 against its pending head and
   retries, with backoff.
3. While a pending publish is older than 2 minutes:
   - the device signs no new feed entries (uploads, edits, moves);
   - a banner says: "Saving is paused: this device couldn't record what it has seen for your
     other devices. Retrying." Reads continue.

   A crash keeps `pending`, and the next start publishes before any write.
4. **A device with no local pin for the vault** (a fresh device or profile) refuses to open the
   vault while the record or the seen-heads witness is unavailable: "Can't compare this
   workspace with your other devices right now. Try again shortly." Hosted sign-in already
   depends on KyIdentity, so this adds no new failure mode.

### 4.5 Reduced assurance, explicit

A device opens with **no floor at all** in these cases:

- no local pin and no record entry for the vault;
- a seen-heads witness checkpoint that carries `restored_ms` newer than the record's last
  entry;
- an identity recovered without continuity (§4.1).

In these cases it shows, before the files: "This device has no earlier record of this
workspace to compare with. Its files match what the witness holds now, but this can't show
whether they are the newest." It offers **Open** and **Cancel**, and the choice is per vault
and per device. Opening writes the head as the first entry. This replaces r1's first-open
notice.

## 5. Restore acceptance

### 5.1 Routine acceptance needs operator evidence

- **Notice.** `RestoreNotice{deployment, restore_id, restored_at, snapshot_at}` is signed with
  an offline **operator restore key**. That key's public half is in the clients' configuration
  next to the witness keys. The operator posts the notice to KyIdentity's append-only
  per-deployment log during the KyDrive runbook step 3. Rolling back KyDrive does not touch
  that log.
- **Checks.** The device fetches the notice from KyIdentity, verifies it, and requires both:
  - `restored_at` is later than the time the device confirmed its newest floor (stored with
    the pin);
  - `snapshot_at` is earlier than that time.
- **With a valid notice,** the manager sees **Accept the restored copy**. The confirmation
  shows the backup time, the lost range ("changes from <time of From> to <time of Lost>,
  sequences a–b") and the notice's restore ID.
- **Without a notice,** a witness ahead of KyDrive is treated as unexplained. The manager sees
  "No restore was announced for this drive. Contact your administrator." There is no routine
  button.

### 5.2 Discard without a notice, and lowering floors

- **Discard path.** A manager can still choose **Discard newer changes…** from the vault's
  manager menu, not from the refusal screen. It requires a fresh KyIdentity sign-in, shows the
  exact range, and asks the manager to type the workspace name. The restart and a summary
  (vault, range, manager, time, whether a notice existed) are appended to KyIdentity's org
  audit log, which org admins can see. KyDrive's restore domain cannot remove that entry.
- **Other devices.** A device whose floor a restart covers (its local pin, or its account
  record) does not open the vault silently. It shows a blocking notice: "<manager> accepted the
  loss of changes made between <time> and <time> on <date> (restored from a backup | no restore
  was announced)." Its choices are **Open the restored copy** and **Not now**. Acknowledging it
  writes the restart's hash into the account record (`acks`), so the user's other devices do
  not ask again. Not acknowledging it keeps the vault closed on that device.

### 5.3 Covering a manager's later-epoch floors

`SignFeedRestart` takes `floors []Head`, the manager's local pin and record head.

- `Epoch` = max(the first epoch the witness does not know, the highest floor epoch + 1).
  Epochs between the current one and `Epoch` are acknowledged as lost whole, so a floor in one
  of them is covered.
- Within the current log, `Lost` may extend to a floor only under a non-zero `restored_ms`, as
  today.
- If `Epoch` would exceed the current epoch by more than 64, signing is refused and the
  operator restores a newer backup.

The server's restart checks (`internal/drive/vault_feed.go`) and the device checks are
unchanged: they already accept skipped epochs.

## 6. Deployment evidence and detection

- **Marker volumes.** Both witnesses' `-marker-file` paths sit on volumes that state snapshots
  and backups exclude, and there is no `SameFilesystem` warning at startup. This is recorded in
  the private cell runbook.
- **Staging drill** (`staging.krotri.app`), recorded as dated private evidence. It runs on two
  browser profiles of one account and on a second account:
  1. Restore KyDrive with a notice.
  2. Restore KyDrive without a notice. The manager must get no routine button.
  3. Restore KyDrive and the feed witness together. The second profile refuses through the
     record.
  4. Restore KyIdentity. Its records are refused through the seen-heads witness.
  5. Restore from a backup that predates a restart.
- **Divergence self-check.** A KyDrive job runs the client's own checks against the feed
  witness, paced through all vaults. The checks are every epoch's checkpoint plus
  `NextUnknown` for the next one, through `pkg/vaultclient`.
  - It exports only aggregate metrics: `kydrive_vault_witness_divergent`,
    `…_restore_marked`, `…_check_errors`, and `…_sweep_completed_timestamp`.
  - The fleet monitor alerts on divergence, unexpected restore marks, persistent check errors,
    or a sweep older than 30 minutes.
  - It is advisory: client refusal is the control, and a malicious KyDrive can lie to it. It
    needs no new route and exposes no per-vault data.

## 7. Web code-delivery boundary

KyDrive serves the hosted web app. Code that KyDrive serves can skip every check in this
document. The guarantee therefore depends on how the code arrived:

| Client state | Protects against |
|---|---|
| Native app (signed), or a web page **Verified by Krotri Verify** (hash-pinned release, extension verdict per the KyVerify notice contract) | R1–R8 as designed, with the residuals in §1 |
| Web page showing the always-on **"Code not verified: you're trusting Krotri's servers for this page."** | Honest restores and rollbacks of the witnesses or KyIdentity (R1, R3–R6, R8). **Not** a malicious KyDrive (R2, R7): it could serve code without the checks |

Product copy and the assurance case claim protection against a malicious server only for the
first row. Org admins can require the first row for key operations with Krotri Verify's
`require_verified` managed policy. The separate-origin browser vault stays staging-only (Q13)
and is not a launch path. Until the signed Krotri Verify envelope is published
(`docs/VERIFYING-RELEASES.md`), the web launch is the second row (owner question 2).

## 8. Native clients (phase 2)

- **Fixture.** `pkg/vaultclient/vaulttest` exports JSON scenarios built from the feed tests:
  - a dropped statement;
  - a dropped manifest;
  - a fork at the pin;
  - a missing restart;
  - a restart covering the pin;
  - skipped epochs;
  - the witness ahead;
  - a fresh device behind the witness.

  It adds record scenarios too:
  - a stale record;
  - a record fork against the local pin;
  - a dropped floor between entries;
  - a 412 race;
  - an outage with and without a local pin;
  - an acknowledged restart;
  - reduced assurance.
- **Real-path tests.** Native hosted rollout (#286 §4.4) also requires each client to pass
  these scenarios through its real storage (keystore-backed pins, the pending flag) and its
  request layer, not by injecting pins. Native clients reach KyIdentity and both witnesses
  directly over TLS.

## 9. Changes by component

| Component | Change |
|---|---|
| `pkg/vaultclient` | `Pins []Head` in `HistoryInput` and `CheckFeed`; `ErrFeedForked`; `SeenEntry` with its sign, seal, pad and verify-chain functions and the floor-superset check; `SignFeedRestart(floors)`; `RestoreNotice` verify; `vaulttest` |
| `cmd/vault-browser` (WebAssembly) | Bridge the new functions |
| `web/` | Read and publish the record around `loadTree`, with a pending flag and pause banner; the reduced-assurance prompt; the notice-gated acceptance; the discard path; the restart acknowledgement notice |
| `internal/drive` | The divergence self-check job and its metrics |
| `cmd/vault-witness` | None (a second instance, configuration only) |
| KyIdentity (separate PR) | The seen-heads GET/PUT with an exact `If-Match`; a seen-heads publisher key; the append-only `RestoreNotice` log and the org audit entries for restarts |
| Ops (private) | The second witness, the operator restore key held offline, the drill, and alerts |
| Docs | `VAULT-INTEGRATION.md` runbook step 3 (post the notice), `ASSURANCE-CASE.md` (§7 rows, residuals), the rollback design's residuals, `CHANGELOG.md`, and the owning AGENTS files |

## 10. Required tests

- **Record (`pkg/vaultclient`, real witnesses):**
  - KyIdentity replays an older valid entry → refused (witness head mismatch);
  - KyIdentity and the seen-heads witness both restored → reduced assurance, never silent;
  - an invalid signature, another account, or another vault → refused, not ignored;
  - an entry that drops a floor → refused;
  - a 412 race and three repeated 412s;
  - a lost PUT response;
  - a crash with `pending` set;
  - an outage, with a local pin (pinned devices read, writes pause after 2 minutes) and without
    one (refused);
  - key rotation continuity, and a recovery without continuity.
- **Forks:**
  - same sequence with a different hash (local against the record);
  - floors in epochs the served restart chain does not reach;
  - a local pin and the record both valid on one history.
- **Restore:**
  - malicious-KyDrive divergence with no notice → no routine button;
  - a replayed old notice → refused;
  - the discard path writes the audit entry;
  - a device whose floor a restart covers stays closed until acknowledged, and the
    acknowledgement reaches the user's other devices;
  - a manager floor in a later epoch is covered (server and client);
  - an epoch beyond 64 is refused.
- **Detection:** the self-check flags a backup restored to epoch E while the witness knows
  E+1, flags check errors, and exports no per-vault labels.
- **Mutation checks:** removing each floor check, the witness head check on the record, or the
  notice check fails a test.
- **KyIdentity:** an exact `If-Match` (a skipped or equal sequence is refused); account
  isolation; account deletion removes the log; the notice log is append-only.
- **Native:** the §8 fixture through real storage. **Drill:** §6, recorded as evidence.

## 11. Questions for the owner

1. **Where does the second (seen-heads) witness run?** Recommendation: on the existing witness
   host, as its own account with its own key and marker volume. That is cheap, and
   independence from KyIdentity is what matters.
2. **What does the web launch claim?** Recommendation: launch the web app on the "Code not
   verified" row of §7. Claim protection against honest restores and rolled-back witnesses or
   identity only. Claim protection against a malicious server only for native apps and for
   pages verified by Krotri Verify once its envelope is published.
3. **Should writes pause when a publish is stuck?** Recommendation: **yes, after 2 minutes**,
   with the banner. Reads never pause.
4. **Should a fresh device refuse while the record is unavailable?** Recommendation: **yes**.
   No override, since KyIdentity is already required for sign-in.
5. **Should the operator restore key be a new offline key or the witness key's escrow?**
   Recommendation: **a new key**, held with the witness key's escrow but separate from it, so
   a restore notice can never sign a checkpoint.
6. **When does member gossip come?** Recommendation: after launch.

## Trust boundary

- **KyIdentity** stores a sealed, padded chain per account. It sees the account, the times of
  appends, the sequence number, and the size bucket (an approximate vault count). It cannot
  forge entries. It can withhold or replay them, but the seen-heads witness detects a replay
  unless that witness is rolled back too.
- **The seen-heads witness** holds only opaque log heads for KyIdentity's publisher key. It is
  the existing binary.
- **The operator restore key** is offline. A notice authorizes only the routine acceptance UI.
  It does not authorize a restart on its own; that still needs a manager's signature.
- **KyDrive's self-check** exports aggregate counts only. No new KyDrive route exists.
- **Web pages** served by KyDrive are trusted only as §7 states.
- **No change** to the feed witness, checkpoint bytes or existing signatures.
