# Vault witness rollback safety

Status: proposed 6 Dec 2026 (owner approved fixing this in the design, not by a manual restore
note). Line references are to `origin/master` at `d753268` unless marked otherwise.

## The gap

`docs/VAULT-INTEGRATION.md:37-40`: "Starting with an older witness database and the same
signing key can let a device with no newer checkpoint accept an old head. Witness state rollback
detection and coordinated restore are release gates." The assurance case says the same
(`docs/ASSURANCE-CASE.md:242-244`).

What the code does today:

- The witness keeps one row per log, `(log, sequence, hash)`, in SQLite
  (`internal/vault/witness.go:87-90`). It only moves a head forward (`Advance`,
  `internal/vault/witness.go:143-199`), and signs the head it holds with the current time
  (`Current`, `internal/vault/witness.go:124-140`). Nothing records how far the database
  had got. A copy restored from a backup opens and serves (`OpenWitness`,
  `internal/vault/witness.go:48-57`, checks only the key identity, `:100-113`).
- A checkpoint is `{head, issued_ms}` signed by the witness key, and is accepted while under
  five minutes old (`VerifyCheckpoint`, `internal/vault/checkpoint.go:114-122`). A restored
  witness signs its old heads with fresh times, so those checkpoints verify.
- A client verifies the signed history the server hands it and then accepts any fresh
  checkpoint naming that history's head (`OpenHistory`, `pkg/vaultclient/shared.go:151-179`;
  `RefreshCheckpoint`, `pkg/vaultclient/session.go:118-124`). It keeps nothing between
  sessions. The design asked for more: a client refuses "a log shorter than, or forked from,
  the head it stored" and "keeps the verified head (`seq` and hash) for each vault on the
  device" (`docs/superpowers/specs/2026-11-22-e2e-vault-design.md:196`, `:202-203`). That
  stored head was never built.
- KyDrive checks every write against its own committed head and wants a fresh checkpoint of
  exactly that head (`internal/drive/vault.go:286`, `internal/drive/vault_documents.go:68`).
  After a capsule restore, a replay may install records only up to the witness's head, and an
  empty replay clears the restore mark when the staged tip is the witness's head
  (`internal/drive/replay.go:148-168`, `docs/VAULT-INTEGRATION.md:78-84`). That rule trusts
  the witness to hold the newest head.

So a witness rolled back to an older head, plus a KyDrive that serves the matching old log,
lets any device open the old head: a removed member is back in the state that device sees,
the vault key is the old generation, and older content is current.

## Threats

| # | Who | In scope? | What they can do today | After this change |
|---|---|---|---|---|
| T1 | Honest operator restores the witness database from a backup (15-minute SQLite backups on the test cell) | Yes | The witness starts silently on older heads | Refused at startup until the operator acknowledges it with `-restore`. KyDrive stays intact, so devices forward the lost receipts and the witness catches up; no device accepts an old head (see "Why an honest restore loses nothing"). |
| T2 | Malicious witness operator, KyDrive honest | Yes | Deny service only: an honest KyDrive serves the full log and refuses any checkpoint not naming its head (`internal/drive/vault.go:286`). The witness has no records and cannot sign a fork that verifies (`pkg/vaultclient/shared.go:92-149`). | Unchanged: denial of service only. The marker does not bind this operator, who controls the file. |
| T3 | Malicious KyDrive, witness honest and intact | Yes | Withhold records: the device gets an old log, the witness names the newer head, the open fails (`pkg/vaultclient/shared.go:158`) | Unchanged, plus a device with a pin refuses the old log before it asks the witness. |
| T4 | Malicious KyDrive and malicious (or rolled-back) witness together | Partly | Any device opens an old head or a fork | A device that has seen a newer head refuses (pin). A device that never saw a newer head (a new device or browser, a reinstalled app) cannot tell and is **out of scope**: nothing it holds says what is newer. Gossip between a member's devices (below) is the only fix and is not built. |
| T5 | Honest coordinated restore: KyDrive capsule restore and witness restore in one incident | Yes, detection only | Both forget the same records; an empty replay clears the restore mark at the old head (`internal/drive/replay.go:166-168`) | The witness refuses to start on the older database until acknowledged, and the procedure orders the two restores. Records both lost exist only on devices: a device that saw them refuses the old log (pin) and a native device holding them replays (`Session.Replay`). A device that never saw them is T4's residual. |

## Candidate mechanisms

| Mechanism | Stops | Cost | Verdict |
|---|---|---|---|
| **Device head pins**: each device keeps the newest head it verified per vault and refuses a history that is shorter or forked at that sequence | T1, T3, T4 and T5 for every device that saw the newer head, whoever rolled back | Small, client-only. Already in the design (`2026-11-22-e2e-vault-design.md:196`, `:202`) | **Build** (`pkg/vaultclient`, the WebAssembly and the web vault) |
| **Monotonic marker outside the database**: every head change bumps a counter in the database and then in a file kept outside the state directory and the backups; the witness refuses to open a database behind it | T1 (silent restore of an older backup); also a database copied back by mistake | Small, witness-only; one extra fsync and rename per head change | **Build** (`internal/vault`, `cmd/vault-witness`) |
| Witness **epoch** in every checkpoint, bumped on restore | Nothing the two above do not: within one log a device already compares sequence and hash, and an epoch cannot tell a new device which head is newest. It would flag a restore to devices. | Changes the signed checkpoint bytes (`internal/vault/checkpoint.go:105-112`), so the deployed witness, KyDrive, the WebAssembly and native apps would all move together | **Not built.** Reconsider if devices should show "the witness was restored". |
| **Re-anchor with a new witness key** on restore | A stolen backup that includes the witness key (an old witness run in parallel) | Every device must learn the new key through a channel KyDrive does not control (the web vault takes it from KyDrive, `internal/api/vault_workspace.go:18-27`). It does not stop the new witness signing old heads. | **Only when the witness key may be compromised.** Part of the procedure, not the default. |
| Client **gossip** of heads between a member's devices, or between members | T4 for a new device | A channel KyDrive does not control, or signed head statements relayed by KyDrive and checked across devices; design work | **Not built.** Named as the fix for T4's residual. |
| **KyDrive publishes** the witness's latest checkpoint | Nothing: KyDrive is the party T3 and T4 distrust, and devices already ask the witness | None | **Rejected.** |

## Recommendation

Build device head pins and the witness marker together. Pins are the security mechanism: they
hold against every combination of witness and KyDrive for devices that have seen the newer
head, and they are what the vault design already promised. The marker stops the one failure an
honest operator is likely to cause, starting a witness on a backup, and turns a silent rollback
into an explicit, logged step with a procedure.

### Device head pins (`pkg/vaultclient`)

- `HistoryInput.Pin *vault.Head`: the newest head this device verified for the vault. The
  verified history must contain it: `Pin.Log` equals the history's log, `Pin.Sequence` is at
  most the history's length, and the record at that sequence hashes to `Pin.Hash`. Otherwise
  `VerifyHistory` and `OpenHistory` refuse with "The vault log is older than one this device has
  seen". A shorter log is a rollback; a different hash at the pinned sequence is a fork.
- `Session.Head()` returns the head of the open vault. The caller stores it after each
  successful open and passes it back as the pin next time. Pins hold no secret.
- `Session.Replay` (`pkg/vaultclient/replay.go:20-52`) already refuses a server log that is not
  a prefix of the device's. It opens from the device's own records, which contain its pin.
- The WebAssembly decodes `HistoryInput` from JSON (`cmd/vault-browser/main_js.go:149-157`), so
  `Pin` passes through unchanged. The web vault stores one pin per vault in `localStorage` on
  KyDrive's origin and passes it on every open (`web/src/vault/client.ts:236-275`). The web
  vault's code comes from KyDrive, so its pin guards against T1 and T5 (an honest operator's
  restore) and a rolled-back witness, not against a malicious KyDrive (T3, T4): that needs the
  signed native apps and extension (Q13).
- Native apps (kydrive-desktop) adopt `Pin` when they move to this `pkg/vaultclient`. Until then
  they keep today's behaviour.

### Witness marker (`internal/vault`, `cmd/vault-witness`)

- The database gets `witness_counter(id=1, value)`, created by `-initialize`. Each `Advance`
  that changes a head adds one to it in the same transaction. After the commit, and before the
  checkpoint is returned, the witness writes the new value to the marker file (temporary file,
  fsync, rename, directory fsync). If that write fails the request answers 503, and every later
  answer naming any head (a retried `Advance` or a `Current` read) first raises the marker to
  the database's counter, or fails too. No head is ever answered before the marker holds it.
- `-marker-file <path>` is required to initialize, serve and restore. It must not be inside
  `-state-dir`, so a backup or copy of the state directory never carries a marker that agrees
  with an old database. Backups must exclude it.
- At startup the witness refuses:
  - a database whose counter is below the marker: "witness database is N head changes older
    than its marker";
  - a missing marker, or a database with no counter (one made before this change);
  - `-initialize` when the marker already exists (a fresh database is the oldest possible).
  A database ahead of the marker (a crash between commit and marker write) raises the marker.
- `-restore` opens the database with the same flags, checks its identity, adds the counter
  table if missing, sets the marker to the database's counter, reports how many head changes
  were lost, and exits. It is the only way past a refusal. It is also the one-time upgrade
  step for a witness initialized before this change, such as the test cell's
  (`kydrive-vault-witness` on heuc1-db-hel1-1).

### KyDrive

No server change. KyDrive already refuses every write whose checkpoint does not name its
committed head (`internal/drive/vault.go:286`, `internal/drive/vault_documents.go:68`), so a
rolled-back witness with an intact KyDrive only refuses writes (409) until a device forwards
the missing receipts, which the web vault does on open (`web/src/vault/client.ts:202-210`,
`:266`). The replay rule that trusts the witness's head (`internal/drive/replay.go:148-168`) is
safe once the witness cannot start silently on an older database; T5 is handled by the
procedure's order. KyDrive also cannot do more: it is the party T3 and T4 distrust.

### Why an honest restore loses nothing

The witness accepts a head only from receipts KyDrive's publisher key signed after KyDrive
committed the record (`internal/vault/witness.go:147-156`, `docs/VAULT-INTEGRATION.md:128-133`).
So KyDrive's database holds every head the witness ever held. With KyDrive intact, every head
the witness lost is still in KyDrive, with its receipts (`GET /api/vaults/{id}/records`), and
any device forwards them; the witness then signs the true head again. Until then:

- KyDrive refuses writes to the affected vaults (checkpoint names an older head than its own);
- a device opening such a vault gets the full log from KyDrive, so the restored witness's older
  checkpoint does not match it and it forwards the receipts first (`client.ts:266`);
- a device can be fooled only if KyDrive also serves the old log, which is T4 (malicious) or T5
  (restored), and then pins decide.

## Restore procedure

Keep, apart from each other: the witness signing key (offline escrow), the witness database
backups, and the marker (on the witness host, outside the state directory and outside the
backups). Run every step as the witness's own account.

**A. The witness database is lost or damaged; the host and its marker survive.**

1. Stop the witness. Leave the marker file alone.
2. Put the newest database backup at `<state-dir>/witness.db`, owner-only.
3. Start the witness as normal. It refuses and says how many head changes the backup lacks.
   That refusal is expected; it proves the marker works.
4. Do not restore KyDrive. Run `vault-witness -restore` with the serving flags (`-state-dir`,
   `-key-file`, `-publisher-key`, `-marker-file`). It prints the number of lost head changes
   and exits.
5. Start the witness. Vaults whose head moved in the lost window refuse writes until a member's
   device opens them and forwards the receipts; every device that saw a lost head refuses an
   older one. Nothing else is needed.

**B. The witness host is lost (marker gone).** Build the new host as in the runbook, with the
same key and the newest backup, and a new empty marker directory. Start: it refuses (no
marker). Run `-restore`, then serve. As A, except that the refusal no longer measures the loss:
the operator must already know the database is a backup. If the witness key may have left the
host's control, rotate it instead: generate a new key, `-initialize` a new database, set
`KYDRIVE_VAULT_WITNESS_KEY` to it and ship it to native apps through their signed
configuration. Every device then re-forwards receipts from genesis, and pins still decide.

**C. KyDrive is also being restored (capsule restore).** Do A or B first and leave the witness
running. Only then restore KyDrive (`docs/RESTORE.md`). The restore marks every vault restored;
devices replay (`Session.Replay`); the mark clears only at the witness's head. Records both
copies lost exist only on devices: a device that saw them refuses the restored log, and a native
device that holds them replays them. A vault no such device reaches stays at its restored head
for devices that never saw more (the T4 residual).

**Never:** copy an older database over a running witness; delete or edit the marker to make the
witness start; run `-initialize` to replace a database (it refuses while the marker exists);
back up the marker with the database.

## Recovery keys and device linking

- A device that links (PKCE approval) or recovers its account with the recovery key starts with
  no pins. Until it has opened a vault, it is in T4's residual for that vault. Pins are per
  device and not synchronised through KyDrive: a pin KyDrive stores could be rolled back with
  everything else.
- The vault invitation is passed through a trusted channel (`docs/VAULT-INTEGRATION.md:195-197`). A client may also pass the
  inviter's current head there and use it as the new member's first pin; `HistoryInput.Pin`
  takes it as is. Not built in the web vault, which has no out-of-band channel.
- A rekey (recovery-key replacement) is a record like any other and is covered by the pin.

## Tests (each fails with its fix reverted)

- `internal/vault`: a database restored from an earlier copy is refused while the marker is
  newer; a missing marker and a pre-change database are refused; `-initialize` refuses an
  existing marker; `-restore` accepts the older database, and forwarded receipts bring it back
  to the true head; a database ahead of its marker raises it.
- `cmd/vault-witness`: a marker inside the state directory is refused; the command-line
  restore flow end to end.
- `pkg/vaultclient`: a device pinned at a newer head refuses an older history that a restored
  witness signs fresh; a fork at the pinned sequence is refused; the same history with no pin
  opens (the T4 residual, stated as a test); after the receipts are forwarded the pinned device
  opens the true head.
- Web vault: the pin is stored after an open and passed on the next one.

## Not built

The epoch, gossip, invitation-carried pins in the web vault, native app adoption, and
witnessing the tree head (`2026-11-22-e2e-vault-design.md:445`). Synchronous off-host
replication of the witness database would shrink A's loss window to zero; it is an operator
choice and changes nothing above.
