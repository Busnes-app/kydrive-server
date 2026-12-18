# Vault client protocol

## Purpose

Share membership verification, revision encryption and editor bindings across native clients
and the WebAssembly adapter.

## Local Contracts

- Verify the independently supplied genesis fingerprint, member keys and current witnessed
  head before opening an account's wrap. Bind revisions and editor access to that verified
  history and scope.
- `HistoryInput.Pin` is the newest head the device verified for the vault (`Session.Head`,
  stored by the caller after each open); a history that is shorter or forked at its sequence
  is refused (`docs/superpowers/specs/2026-12-06-vault-witness-rollback.md`). A nil pin needs
  `FirstOpen`; a `Session` also refuses any head below the one it last opened per vault.
- `ConfirmReplay` is the replay after a witness restore that lost heads: it includes `ConfirmHead`
  (the device's own verified head, which may be past the witness's) on the final batch before
  checking `vault.MaxReplayBytes` (splitting a single final record that exceeds the limit with
  `ConfirmHead` into a staging batch followed by an empty confirming batch), and refuses early
  when the caller is not a manager for every batch (at the checkpoint record when absent from an
  earlier batch, or at the batch end).
- Callers own transport, enrollment, session serialization and durable key storage. Native
  clients keep secrets in the OS keystore. The standalone staging adapter keeps its fixture
  key storage local.
- Recovery keys are age hybrid identities; the signing half derives from their text. Show it
  once and never send it. Accept a replaced key only through `VerifyRecoveryChain` from a
  fingerprint the caller already trusts (the chain may start in that key's era, not after),
  and a `rekey` record only when the target's chain in `HistoryInput.Recovery` moves the
  pinned key to the new one. Keep `HistoryInput` additive. `Session.Replay` includes
  the verified recovery segment for each rekey and terminal membership for batches where
  the caller has yet to join. It splits at the signed JSON size and record limits.
- `tree.go` keeps the encrypted tree. `VerifyFeed` applies feed entries to a `Tree` only when
  each statement chains to the verified tree head, is signed by an editor at a verified
  membership head that never goes back, and obeys the server's tree rules, and each file's
  versions are contiguous. `CheckSnapshot` trusts a snapshot only against that tree.
  `SignTreeChange` seals names (AES-256-GCM under HKDF of the generation key) and tags them
  with the name-index key bound to the parent.
- `feed.go`: the feed log (rollback spec, "the feed log"). `VerifyFeed` links every entry into
  `vault.FeedLink`'s chain, one witness log per restart epoch, and unconfirms the tree.
  `CheckFeed` confirms it only when the feed holds the caller's `Pin` (or `FirstOpen`) and the
  Session's feed floor, every earlier epoch's witness head (skipped epochs included; `FeedLogs`
  and `Tree.Epochs` list every epoch up to the current) is held or acknowledged lost, the
  current epoch's checkpoint names exactly its head (`ErrFeedBehind` when ahead) and the next
  epoch is `NextUnknown`. Callers show and sign nothing while `Tree.Confirmed` is false.
  Floors (rollback protection spec §4.3, `docs/superpowers/specs/2026-12-17-vault-rollback-protection-design.md`):
  `FeedCheck.Pin`, `Pins`, the seen-heads `Record` slot and the Session's floor are each checked
  on their own (`Tree.checkFloor`): held, or covered by a verified restart. The same log and
  sequence with another hash, or two floors that disagree at one position (even one a restart
  covers), is `ErrFeedForked`, which outranks a rollback (a skipped epoch's sequence 1 must be its
  anchor's genesis); `SignFeedRestart` refuses such floors
  too; a non-zero
  `Record.Via` must be a served restart starting the slot's epoch. `HistoryInput.Pins` does the
  same for the membership log.
  `SignFeedRestart(t, RestartInput)` (managers) acknowledges the loss up to the witness's head,
  or up to a floor of the current epoch when the checkpoint carries `restored_ms`, into
  `max(FirstUnknown, highest floor epoch + 1)` (at most `vault.MaxFeedEpochSkip` ahead and below
  `vault.MaxFeedEpochs`; skipped epochs lost whole). It refuses when any floor stays uncovered.
  With a `RestoreNotice` it signs exactly the notice's restart after `vault.VerifyRestoreNotice`;
  without one it signs the discard restart (`vault.NoNotice`). A restart verifies only from a
  manager at a verified membership head, with `From` equal to the computed head, within the
  epoch caps. `CheckRestartNotice` is a reader's check of a feed restart against its notice
  (issued and bound; freshness was the acceptance check). Restart refusals are the sentinels
  `ErrRestoreNotCovered`, `ErrRestoreNotice` and `ErrRestoreEpochCap`.
- `cancelled.go` (§4.4 cancelled list): `SettleIntent` settles a stored `WriteIntent` (ID: 12
  hex digits of Unix-ms time, then 80 random bits) against a feed `CheckFeed` accepted and the
  cancel answer: the feed holding H publishes; `cancelled` or `expired` without H adds H and
  every entry record to the device's `Cancelled` list (kept with the pins for the vault's
  lifetime, never pruned); a full list (`MaxCancelled`, 256) keeps the intent
  (`ErrTooManyCancelled`, reseed). `FeedCheck.Cancelled` makes `CheckFeed` refuse a feed holding
  a listed head or any listed entry record at any position (`ErrFeedCancelledSaved`); a damaged
  list closes the vault (`ErrCancelledDamaged`): `DecodeCancelled` takes the
  recorded count the device stores with the pins (`Cancelled.Recorded`), so a zero-byte, absent
  or shortened list after a cancellation is damaged; only a device that never cancelled may have
  no list. A cancel answer for a write whose entries the settled feed already holds at another
  position still records the write, and returns `ErrFeedCancelledSaved` with the tree
  unconfirmed: store the list, delete the intent, show nothing. `DecodeIntent` reads an intent
  stored under its own key (at most `MaxIntentBytes`, checked before parsing); anything else is
  `ErrIntentDamaged`, which closes the vault. `Tree.Holds` tells a head the feed holds from one
  a restart only covers (the acknowledgement check, §5.2).
- `seen.go`: the cross-device seen-heads record (§4). `SeenEntry` is a fixed-width encoding
  (slots padded to 16/64/256/1024/4096 vaults; more is refused) signed with the account key
  under `kydrive-seen-heads-v1` and sealed with age to the account recipient, always with two
  recipient stanzas (a successor's second is the new key, any other entry's a discarded padding
  key), so the sealed size depends on the bucket alone. `NoContinuity` is a chain flag: the
  chain's first entry sets it and every later entry carries it unchanged, rollovers and
  rotations included. Each entry signs its own log index, sequence and previous hash. `VerifySeen`
  checks every entry from the pin (or the current log's start) to the head: digest, chain,
  decryption, signature, position, `CheckSeenFloors` against the entry before, rollover after
  exactly `SeenLogEntries` entries, successor and first entry naming each other's key, a head
  that is a normal entry, and a fresh seen-heads witness checkpoint naming exactly the head
  (`ErrSeenBehind` when ahead). A gap is `ErrSeenRefused`. Keys come only from the device's own
  identities. `StartSeen`, `SeenRecord.Append` (rollover included) and `Rotate` write entries;
  `SeenRecord.Reduced` is §4.5. KyIdentity storage and the web flow are separate PRs.
- `stream.go` seals and opens revisions of any size in bounded memory. `BeginSeal` and
  `BeginOpen` apply the same checks as `SealRevision` and `ReadRevision` (they share
  `revisionKey`); the sealer signs only if the document (head, generation, checkpoint age) is
  unchanged at `End`, and the opener's `End` refuses unless the whole ciphertext's size and
  SHA-256 equal the manifest. The opener runs age in a goroutine fed over channels, so it never
  waits on a JavaScript event.
- `ChangeMembership` takes `Role` for `add` (default editor) and the `role` action, which
  rotates the key as `vault.VerifyRecord` requires.
- `vaulttest/` is the rollback-protection conformance suite (spec §8). `Generate` builds the
  scenarios from this package's own signing API with checkpoints signed at that moment
  (`vault.SignCheckpoint`). Each scenario is the device's stored `State`, what the servers serve
  per step (`Served`) and exactly what the device must show, send and store (`Want`): `Check`
  compares the result, KyIdentity's record after the step and the whole stored state, and a
  refusal must leave storage unchanged. Returned restarts must verify as the served feed's next
  entry. `Run`/`Play` drive a `Device` (a new app start per step) over a `Transport`;
  `ServedTransport` plays KyIdentity's seen-heads PUT (If-Match, scripted 412s, lost responses,
  outages) and the seen-heads witness, which it signs for with the fixture's test key.
  `Reference` is this package as a device over a `Storage` (`MemoryStorage`), with the browser
  key names: it publishes before display (§4.4), re-anchors after a seen-heads witness restore,
  asks for per-device acknowledgements (§5.2), and never pins a head the record does not hold.
  It is also the web client's device: `cmd/vault-browser` runs it over the page's `localStorage`.
  `Config.Recovery` passes members' recovery chains to history verification; `Result.Session`
  and `Result.Tree` (not serialised) are what an open showed. With no `SeenWitnessKey` the
  deployment is recordless: feed floors only, nothing published, never `Reduced`, and a device
  that already holds a record pin refuses (`seen_refused`) rather than drop the record
  (`TestRecordlessDeployment`). `RestartByLink` finds the restart an `ack_required` names, and `OpenAcknowledging` acknowledges
  only the restart hashes the user was shown (`TestAcknowledgementIsForTheRestartShown`).
  `forge.go` is a test-only record signer for entries the writer refuses (floor drops, early
  rollovers); `TestForgeMatchesWriter` keeps its encoding in step. `cmd/vault-conformance`
  exports the fixtures as JSON for clients outside Go; they expire with the checkpoints
  (5 minutes) and hold throwaway private keys. Add a scenario for every new refusal or floor;
  `TestSuiteCatchesMissingChecks` must fail a named scenario when a check is dropped.
- Keep crypto portable between native Go and WebAssembly. Use the protocol in
  `internal/vault`, age hybrid recipients and `ky-primitives/hybridsig`.

## Verification

- `go test -race -count=1 ./pkg/vaultclient/... ./cmd/vault-conformance`
- CI runs `./pkg/vaultclient/...` through `go_js_wasm_exec` with `GOOS=js GOARCH=wasm`.
