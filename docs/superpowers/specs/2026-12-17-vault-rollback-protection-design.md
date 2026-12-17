# Vault rollback protection: launch closure

Status: design, 17 Dec 2026. It goes to a council before any build. It covers the launch item
"Drive rollback protection": a server that is malicious, or restored from a backup, must not
silently serve an older encrypted tree or file version to a client that has already seen a
newer one.

Most of this is already built. Membership pins and the witness marker came in #280 (the
[witness rollback design](2026-12-06-vault-witness-rollback.md)). The feed log came in #301
(merged 16 Dec; that spec's section "Tree and file rollback: the feed log"). #301 closed the
"tree and file rollback" gate in `docs/VAULT-INTEGRATION.md`. This document does not redesign
that work. It:

1. maps each requirement of the launch item to the built mechanism and its test (§2);
2. names what is still open for a hosted launch (§3);
3. designs the four remaining pieces: the cross-device seen-head record (§4), launch evidence
   for the deployment (§5), the native conformance fixture (§6) and the web wording for a first
   open (§7).

## 1. Threat model

| # | Event | Built protection | Still open |
|---|---|---|---|
| R1 | KyDrive's database restored from a backup (honest) | The witness holds the newer feed and membership heads. Every device refuses, KyDrive fences writes (`feed_restored`), and a manager accepts the restored copy (signed restart). | Deployment drill evidence (§5) |
| R2 | KyDrive malicious: it withholds feed entries or serves an old tree or version | The device pin plus the witness checkpoint and `NextUnknown`. A manifest is bound to its tree entry (`openBegin`). | The web vault loads its code from KyDrive's origin, so it cannot defend against R2. Native and separate-origin clients can. |
| R3 | Witness database restored, or the witness replaced | The marker refuses silent starts. `-restore` stamps `restored_ms`. Devices forward KyDrive's receipts and the witness catches up. | Marker failure domain on the hosted cell (§5) |
| R4 | KyDrive and witness rolled back together (coordinated restore, or both malicious) | A device whose pin is past the rollback refuses. Under `restored_ms` a manager restart can cover the manager's own pin. | A device that never saw the newer head accepts it (the T4 residual). Pins past every manager's pin brick that device. Both are §4. |
| R5 | A user with several devices: device A saw head N and device B saw only M < N | Each device is protected only by its own pin | §4 |
| R6 | A new device, a cleared browser profile, or a recovered account | `FirstOpen` plus the witness check. An honest witness still protects it. | Under R4, §4. Under R2 on the web, the wording in §7. |
| R7 | A native client that skips the check | #286 blocks native hosted rollout until the feed gate is built | A shared refusal fixture to prove it (§6) |

Out of scope: a malicious operator controlling KyDrive, the witness and KyIdentity together
against a device that saw nothing newer. Content integrity of a version the tree names is
already covered by the manifest digest.

## 2. Requirement → built mechanism

| Brief asks for | What exists | Where | Tests |
|---|---|---|---|
| Client-signed monotonic tree head or epoch | The feed log: every tree statement, version manifest and restart is a `vault.Link` in a hash chain. Each restart epoch is its own witness log anchored on the membership log. Statements and restarts are member- or manager-signed. Epochs move only through manager-signed `FeedRestart` | `internal/vault/feed.go` | `TestFeedLogVectors`, `TestFeedRestartSignature` |
| Per-file version counters bound into encrypted metadata | `Revision.Number` must be one past the file's last, and the manifest sits in the chain, so a dropped newest version shortens the feed head. The manifest binds the ciphertext digest, and the WebAssembly refuses a downloaded manifest that differs from the tree's | `pkg/vaultclient/tree.go`, `cmd/vault-browser/main_js.go` (`openBegin`) | `TestCheckFeedRefusesOlderTreeAndVersion` |
| Witness checkpoints | Unchanged witness. Devices forward feed receipts (`GET /api/vaults/{id}/feed/receipts`) | `cmd/vault-witness`, `internal/api` | `TestVaultFeedRollbackAndRestart` |
| Client check on every open and sync | `VerifyFeed` unconfirms the tree on every applied entry, and `CheckFeed` confirms it. Nothing is listed, signed or opened while unconfirmed | `pkg/vaultclient/feed.go` | as above |
| Highest-seen storage on the client | Membership pin `kydrive-vault-head:<user>:<vault>`, feed pin `kydrive-vault-feed:<user>:<vault>`, plus a per-`Session` floor. Damaged pins fail closed | `web/src/vault/client.ts` | `web/src/vault/vault.test.tsx` |
| Fail closed with a clear message | `ErrFeedRolledBack`, heading "These files are older than before" | `pkg/vaultclient/feed.go`, `EncryptedDrive.tsx` | `TestFeedRefusalsMatchTheWebVault` |
| Legitimate admin restore | Witness runbook steps 1–3. A manager uses **Accept the restored copy** (a restart), or a lossless confirm | `docs/VAULT-INTEGRATION.md` | `TestCheckFeedRestartAfterRestore`, `…CoordinatedRestore`, `…SecondRestoreAcrossRestart` |
| Migration for existing vaults | Schema 52 fills epoch-0 links. The guarantee starts at each vault's first witnessed feed head | `fillVaultFeedLinks` | `TestVaultFeedLinksOnSchema52Upgrade` |

## 3. What is still open

- **O1 (R4–R6).** Pins live on one device only. A second device, a new browser or a recovered
  account knows nothing its siblings saw. This is the only remaining protocol gap. §4.
- **O2 (R1, R3).** No evidence yet that the hosted cell deploys what the runbook assumes: the
  marker on its own volume, a witness key distinct from KyDrive's backups, and an end-to-end
  restore drill on staging. §5.
- **O3 (R7).** Native clients are covered only by prose (#286 §4.4, #301's native list). §6.
- **O4 (R2, R6, web).** When a web first open happens with no pin, the user is not told. §7.

## 4. Cross-device seen-head record (O1)

**Idea.** For each vault, each device keeps the newest heads it confirmed. It mirrors them into
one record per account, held by **KyIdentity**. KyDrive cannot write to KyIdentity, and a
KyDrive restore does not roll it back. Hosted devices already get their vault keys from the
KyIdentity keyring (the single encryption setup, owner decision of 7 Dec), so every device of
an account already authenticates there. No new cryptography: the record is signed with the
account's existing vault signing key (`hybridsig`) and encrypted to the account's own
keyring recipient (age, the same wrap the keyring uses).

**Record.** `SeenHeads{account, version, vaults: {vault_id: {membership: Head, feed: Head,
feed_epoch}}}`. It is signed under the domain `kydrive-seen-heads-v1` and sealed to the account.
`version` is a counter.

**Server (KyIdentity).** A KyIdentity PR adds `GET/PUT /api/v1/drive/seen-heads`. The routes
are authenticated like the other `/api/v1/drive/*` binding routes, by token plus device
proof-of-possession. KyIdentity stores one opaque blob per account and accepts a PUT only when
`version` is greater than the stored one (compare-and-swap, with 409 on a race). The record is
opaque to KyIdentity. KyIdentity keeps it for the account's lifetime and deletes it with the
account.

**Client.**

1. On open, fetch and verify the record (signature by the account's own key, with the vault in
   it) before `VerifyHistory` and `CheckFeed`. The effective pin is the higher of the local pin
   and the record's head for that vault (the same log means a higher sequence). Heads in
   different epochs are compared by epoch first.
2. A pin taken from the record is used like a local one. The served feed or log must contain
   it, or an acknowledged restart must cover it. Otherwise the device refuses with the same
   message.
3. After `CheckFeed` or `OpenHistory` passes, if the new head is past the record, the device
   merges (taking the higher head per vault), increments `version` and PUTs. On a 409 it
   re-reads, merges and retries, at most 3 times. A failed PUT never blocks the open: the
   record is a floor, not a gate.
4. If KyIdentity is unreachable, the device uses its local pins and shows no extra state.
   KyIdentity being down is not a rollback.
5. In a manager restart, `SignFeedRestart` takes the effective pin as its manager evidence. Its
   restart can then cover any pin the manager's account recorded from another device, which
   removes the "pinned past every manager's pin" dead end for managers. A member's record never
   feeds a manager's restart. That stays a manager's own evidence.

**What it closes.** It closes R5 and R6 under R1, R3 and R4, provided KyIdentity is not also
rolled back. A KyIdentity restore takes the record back to an older floor. That is safe: the
floor only goes down to what the devices still hold locally. It does not close a single-device
user's new device under a malicious KyDrive, witness and KyIdentity together (out of scope).

**Rejected alternatives.**

- Storing the record on KyDrive: KyDrive is the party R2 distrusts, and its restore takes the
  record back with it.
- Storing it on the witness: R4 includes the witness.
- Gossip between members: it needs a channel KyDrive does not control for every pair of
  members. That is too much design for launch.

## 5. Launch evidence for the hosted deployment (O2)

These items add no protocol. They prove the deployment matches the runbook.

- **Marker volume.** On the hosted cell, the witness's `-marker-file` sits on a separate
  persistent volume that state snapshots and backups exclude. The startup log has no
  `SameFilesystem` warning. Record the check in the cell's private runbook, not in this
  public repository.
- **Restore drill on staging** (`staging.krotri.app`), recorded as a dated evidence file in the
  private ops repo:
  1. Snapshot KyDrive.
  2. In one test vault, add a file and a version on two devices (a browser plus a second
     browser profile).
  3. Restore KyDrive from the snapshot.
  4. Confirm both devices refuse, writes return 409, and the manager's **Accept the restored
     copy** reopens both.
  5. Repeat with the witness restored too (runbook step 3).
- **Head-divergence monitor.** The fleet monitor on `docker.urlxl.us` runs outside the cells.
  Each poll compares KyDrive's current feed and membership head for each vault with the
  witness's head for the same log (`GET /v1/logs/{log}`). It alerts when the witness is ahead
  for longer than 10 minutes. That catches an honest R1 or R3 before users report it.
  - KyDrive needs one read-only route for this: `GET /api/admin/vault-heads`, protected by an
    ops token. It returns `{vault_id, membership: Head, feed: Head, epoch, restored,
    feed_restored}`.
  - Heads are opaque hashes, so the route exposes no names, members or sizes. It is paged by
    `vault_id`.

## 6. Native conformance fixture (O3)

Phase 2 clients (kydrive-desktop, KyDrive for Android) adopt the vault API and must pass the
same refusals as the web vault. Add `pkg/vaultclient/vaulttest`, which exports scenario
fixtures built from the existing feed tests. Each fixture holds: a served feed, witness
answers (checkpoints and `NextUnknown`), an input pin or `FirstOpen`, and the expected result
(accept with head H, `ErrFeedRolledBack`, or `ErrFeedBehind`).

The scenarios are the existing feed tests:

- dropped newest statement;
- dropped newest manifest;
- fork at the pin;
- missing restart;
- restart covering the pin;
- skipped epochs;
- witness ahead;
- fresh device behind the witness.

`go run ./pkg/vaultclient/vaulttest -export dir/` writes them as JSON. Desktop runs them
through its `pkg/vaultclient` build. Android runs them through its crypto core (#286, Decision
2) in CI. Native hosted rollout stays blocked (#286 §4.4) until both pass the fixture and
store the feed pin in keystore-backed storage. They also need the §4 record, which they reach
directly over TLS.

## 7. Web first-open wording (O4)

When the web vault opens a vault with no local pin and no seen-head record (or no KyIdentity
answer), it shows a one-line, dismissible notice: "First time this browser opens this
workspace. Its files were checked against the witness." No notice appears on later opens. The
point is that a cleared profile is visible, not silent. The open is not blocked. The
separate-origin browser vault (`deploy/vault-browser/vault.mjs`) does the same.

## 8. Changes by component

| Component | Change |
|---|---|
| `pkg/vaultclient` | `SeenHeads` type, its signature and seal, `MergeSeenHeads`, `EffectivePin`. `SignFeedRestart` accepts the effective pin. Plus the `vaulttest` fixture and its exporter |
| `cmd/vault-browser` (WebAssembly) | Bridge `seenHeadsOpen`, `seenHeadsMerge` |
| `web/` | Fetch, merge and PUT the record around `VaultSession.open` and `loadTree`. The §7 notice |
| `internal/api`, `internal/drive` | `GET /api/admin/vault-heads` (ops token, read-only) |
| KyIdentity (separate PR) | `GET/PUT /api/v1/drive/seen-heads`: opaque blob per account, `version` compare-and-swap |
| Witness | None |
| Native clients (phase 2) | Pass the §6 fixture. Store pins in keystore-backed storage. Use the §4 record. Offer managers `SignFeedRestart` |
| Docs | `VAULT-INTEGRATION.md` runbook (the seen-head record, the monitor, the drill), `ASSURANCE-CASE.md` (R4–R6 residuals), the residual sections of the rollback spec, `CHANGELOG.md`, and the AGENTS files that own the changed paths |

## 9. Required tests

- `pkg/vaultclient`, real witness:
  - device B, with no local pin, refuses a rolled-back feed and log using A's record;
  - the record from another device must be contained in the served feed;
  - a record covered by a restart is accepted;
  - a forged record (another account's key) or a record for another vault is ignored and
    logged, never trusted;
  - merging keeps the higher head per vault across epochs;
  - a manager's restart covers a pin recorded only by the manager's other device;
  - KyIdentity unavailable falls back to local pins.
- Mutation checks: removing the record lookup, or the containment check, fails a test.
- `vaulttest`: every exported scenario round-trips and gives the same result through the Go
  client and through the WebAssembly bridge.
- `web/`: the notice appears on a first open with no record and not on a second. A record PUT
  conflict re-merges. A refused open does not PUT.
- `internal/api`: `vault-heads` needs the ops token, returns only heads and marks, and pages.
- KyIdentity: compare-and-swap refuses a lower or equal `version`, account isolation holds, and
  deleting the account removes the record.
- Staging drill (§5) recorded as evidence. It is not a CI test.

## 10. Questions for the owner

1. **Does §4 block launch, or follow it?** Recommendation: **block launch for the web vault.**
   Without it, under a coordinated restore (R4) a user's second browser shows older files as
   current. It is small (one KyIdentity route, a client merge), and the keyring channel
   already exists.
2. **Where should the record live?** Recommendation: **KyIdentity.** The alternatives
   are KyDrive (rejected: R2) and the witness (rejected: R4). A separate service is more to
   operate for no gain.
3. **Should the monitor (§5) page or only warn?** Recommendation: **page.** A witness ahead of
   KyDrive for 10 minutes means a restore happened or something is wrong, and users will see
   the "older than before" refusal anyway.
4. **Should the web first-open notice (§7) be shown?** Recommendation: **yes, dismissible and
   once per vault per browser.** It costs nothing and makes a cleared profile visible.
5. **Should member gossip (closing R4 for members with no record) be part of this?**
   Recommendation: **no; after launch.** §4 covers each user's own devices. Covering other
   members needs a channel between members that KyDrive does not control.

## Trust boundary

- The new KyIdentity route stores an opaque, account-sealed blob. KyIdentity learns only that
  an account has a record and when it changes.
- The record is trusted only after the device verifies its signature against the account's own
  vault key. It can only raise a pin, never lower one.
- The ops route exposes per-vault opaque heads and restore marks to the monitor's token. It
  exposes no names, members, sizes or ciphertext.
- No change to the witness, its key handling or the checkpoint bytes.
