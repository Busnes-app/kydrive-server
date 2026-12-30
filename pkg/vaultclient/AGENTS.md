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
- `ErrClock`: a checkpoint is right in everything but its time. `OldAnswer` keeps an old answer out of
  it: one dated over a minute before the newest this Session accepted from any witness
  (`Session.Witnessed`) is an ordinary refusal. Check witnesses through `Session.verifyCheckpoint`,
  which does both, and return its `ErrClock` only after every refusal of your own (restart, replay,
  open, reading a revision, opening an editor); after several checkpoints ask `OldAnswer` again. `Witnessed` never goes down: a new Session gets the date with `RaiseWitnessed`, and
  `vaulttest.Reference` counts the seen-heads witness's too. The device's code for it is
  `vaulttest.Clock`; like every refusal it opens nothing.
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
  versions are contiguous. An entry that names its place (`vault.FeedEntry.After`) is taken only
  directly after that head, and after the first such entry none may lack it (`TestChangesHoldAtOnePlace`).
  `CheckSnapshot` trusts a snapshot only against that tree.
  `SignTreeChange` seals names (AES-256-GCM under HKDF of the generation key) and tags them
  with the name-index key bound to the parent.
- `stored.go`: the verified feed for a device to store across restarts (`SealFeed`, `OpenFeed`).
  Sealed with a key from the account's own identity, bound to the account, device, vault and
  `StoredRules`. It holds the members' head, the last entry's position and link, and every entry
  without its signature but with its `Record`, which covers the signature; restarts keep theirs.
  Only a tree made `Storable` (`Reference.Store`, before its first entry) keeps what this takes, so
  clients that store nothing pay nothing. `ErrStoredFeedSize`: over `MaxStoredFeed`, don't try again.
  `OpenFeed` applies every rule of `VerifyFeed` but the signatures (`addFeed`) and gives an
  unconfirmed tree: only `ContinueFeed` and `CheckFeed`, with the witness's current checkpoint,
  make it one to show, so an older stored feed only means more to read (`TestStoredFeedPutBack`).
  Raise `StoredRules` with every change to those rules or to how a signature is checked, a fixed
  mistake above all. `TestStoredRulesVersion` fails when their sources change and it does not: those of
  this package it names, `internal/vault` without the witness's, and what checking a signature and a
  digest takes from modules and Go, as built for the browser. So it fails after such an update too.
- `local.go`: a note a device keeps for itself about a vault, such as where an unfinished upload
  belongs (`SealLocal`, `OpenLocal`). Under the same key as `stored.go`, bound to the account, device
  and vault. It proves nothing about the vault: check it against a confirmed tree.
- `feed.go`: the feed log (rollback spec, "the feed log"). `VerifyFeed` links every entry into
  `vault.FeedLink`'s chain, one witness log per restart epoch, and unconfirms the tree.
  `CheckFeed` confirms it only when the feed holds the caller's `Pin` (or `FirstOpen`) and the
  Session's feed floor, every earlier epoch's witness head (skipped epochs included; `FeedLogs`
  and `Tree.Epochs` list every epoch up to the current) is held or acknowledged lost, the
  current epoch's checkpoint names exactly its head (`ErrFeedBehind` when ahead) and the next
  epoch is `NextUnknown`. Callers show and sign nothing while `Tree.Confirmed` is false.
  A tree a check verified may be kept, in memory or sealed (`stored.go`), and brought up to date (`ContinueFeed`, asked for
  after `Tree.Resume`) while the vault's members are exactly the ones it was verified with
  (`Continues`). The answer must start with the last entry the tree holds, else read the whole
  feed into a new tree; `CheckFeed` then judges it like one read whole, but a refusal counts only
  after a read of the whole feed. A continued tree holds only what this device verified: that the
  server changed an entry before the last one held shows at the next whole read, not before. `vaulttest.Reference.Kept`
  does this over a `FeedContinuer`, and `TestKeptFeedConformance` runs the whole suite with it, stored between the steps too.
  A Transport that is also `FeedParts` gives a whole feed in parts, verified one after the other
  into one tree; any part that fails or does not come leaves no tree (`TestFeedInPartsConformance`,
  `TestFeedPartFailureKeepsNothing`). An answer to a continuation that says it is whole is such a
  first part: it never continues the kept feed (`TestWholeAnswerIsReadToItsEnd`).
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
  lifetime, never pruned); a full list (`MaxCancelled`, 4096, matching
  `MaxSeenVaultEvidence`) keeps the intent, the list and the evidence (`ErrTooManyCancelled`:
  read-only until a manager reseeds the vault, §5.3); a write already on the list settles as cancelled again, so its
  intent stays until the record holds its evidence. `FeedCheck.Cancelled` makes `CheckFeed` refuse a feed holding
  a listed head or any listed entry record at any position (`ErrFeedCancelledSaved`), and
  `FeedCheck.Evidence` (the record's items for the vault) does the same for writes another device
  of the account cancelled (`ErrFeedCancelledElsewhere`, which is an `ErrFeedCancelledSaved`); a damaged
  list closes the vault (`ErrCancelledDamaged`): `DecodeCancelled` takes the
  recorded count the device stores with the pins (`Cancelled.Recorded`), so a zero-byte, absent
  or shortened list after a cancellation is damaged; only a device that never cancelled may have
  no list. A cancel answer for a write whose entries the settled feed already holds at another
  position still records the write, and returns `ErrFeedCancelledSaved` with the tree
  unconfirmed: store the list, delete the intent, show nothing. `DecodeIntent` reads an intent
  stored under its own key (at most `MaxIntentBytes`, checked before parsing); anything else is
  `ErrIntentDamaged`, which closes the vault. `Tree.Holds` tells a head the feed holds from one
  a restart only covers (the acknowledgement check, §5.2). `Tree.HoldsOp` tells whether the
  feed holds exactly one signed statement: a client reports a tree change as saved by that, never by
  the server's answer.
- Changes signed today name their place, and `WriteIntent.Item` says so: such a write is never listed or
  published. In the feed it publishes; it is `IntentDead` once the feed went on from its base without
  it (every device computes that), and before that on the server's word. For that one case, a 409 or a lost
  answer with the head unmoved, `Reference` keeps it aside (`State.Refused`, at most 16 for one head, one
  item's repeats going first, damaged means none): if it comes after all the feed stays open, `Result.Late`
  names the item and `Result.LateIntent` the write, so a client is silent only to whoever sent that very write
  and sees it succeed. It stays stored until the run that names it ends. The list and the
  evidence of older writes stay in force and gain nothing (`TestSettlePlacedIntent`, vaulttest `place/`).
- A write from before that which KyDrive refused (a 409) is settled like any other intent: cancelled,
  listed and published as evidence. Neither the refusal nor a feed position another entry took
  proves it can never land, because a covering restart can free that position for a fresh
  device; the evidence refuses it at any position (vaulttest
  `evidence/refused-write-replayed-after-a-rewind`). Each refused write spends a head and a
  record item, so the caps are sized for ordinary conflicts.
- `seen.go`: the cross-device seen-heads record (§4). `SeenEntry` is a fixed-width encoding,
  version 2 only (slots padded to 16/64/256 vaults, more refused with `ErrTooManyVaults`; then the shared
  cancellation evidence, `SeenEvidence` items sorted and unique (a decode re-encodes and compares,
  so unsorted, duplicate or unknown-kind items are refused), padded to 64/256/1024/4096/5632 items
  and always present, at most `MaxSeenVaultEvidence` (4096) per vault and `MaxSeenEvidence`
  (5632) per account for its lifetime, `ErrTooManyCancelled` past either (`ErrAccountTooManyCancelled`,
  which is one, past the account's: a reseed does not clear it). Each slot ends in a one-byte
  hold (`SeenSlot.Held`): set when a cancellation meets a cap, kept by `CheckSeenFloors` with the
  slot's feed head, epoch and Via unchanged, and ended only by the reseed or the record reset
  (KyDrive K1 to K4); `CheckFeed` refuses any feed but a held slot's head (`ErrFeedPastHold`). These are the owner's option C
  caps, kept until KyIdentity's quota rises past 512 MiB: the largest entry stays under
  KyIdentity's 2 MiB as base64 and two full logs (468,513,056 bytes with receipts) under its
  512 MiB, `TestSeenSizesAgainstKyIdentityLimits`; `Limits` returns them), signed with the account key
  under `kydrive-seen-heads-v1` and sealed with age to the account recipient, always with two
  recipient stanzas (a successor's second is the new key, any other entry's a discarded padding
  key), so the sealed size depends on the bucket alone. `NoContinuity` is a chain flag: the
  chain's first entry sets it and every later entry carries it unchanged, rollovers and
  rotations included. Each entry signs its own log index, sequence and previous hash. `VerifySeen`
  checks every entry from the pin (or the current log's start) to the head: digest, chain,
  decryption, signature, position, `CheckSeenFloors` against the entry before, rollover after
  exactly `SeenLogEntries` entries, successor and first entry naming each other's key, a head
  that is a normal entry, and a fresh seen-heads witness checkpoint naming exactly the head
  (`ErrSeenBehind` when ahead). `CheckSeenFloors` also keeps every evidence item. A gap is
  `ErrSeenRefused`. Keys come only from the device's own identities. `SeenRead.Launch` is the
  launch read rule (no seen-heads witness, §4.2): it must come with no witness key or checkpoint
  (and a witness key needs it unset), runs every check but the witness's on the answer the caller
  fetched live in this open, and returns a record that is not `Witnessed`; the record pin is then
  the only check on KyIdentity. `StartSeen`, `SeenRecord.Append` (rollover included; both add
  evidence) and `Rotate` (carrying it) write entries; a write that starts a log carries its
  `Anchor` (sequence 1, sealed bytes = the anchor text, so KyIdentity's log ID is `SeenLog`),
  which the transport PUTs first unless the head is exactly that anchor (the write's log,
  sequence 1, the anchor's hash as log ID and hash; a 412 on the anchor re-reads once), since
  KyIdentity starts a log only at sequence 1. Reads drop the anchor; a log holding only its anchor
  has no entries. `StartSeen` writes log 0, or any later log with `noContinuity` after a reset or
  discard (KyIdentity #473 §7.5 step 6, K1), anchor first in either case. The reference device
  takes a witness at exactly its key's log 0 anchor as no record yet, always in reduced assurance
  (floors or not), and refuses any other witness head for that log; a start that completes a
  log holding its anchor alone (log 0, or a log after a reset or discard) likewise refuses a
  witness holding anything but that anchor; `SeenRecord.Evidence` and `HoldsEvidence`
  read it; `SeenRecord.Reduced` is §4.5. `TestSeenSizesAgainstKyIdentityLimits` reports the
  largest entry and a full log against KyIdentity's limits. KyIdentity storage and the web flow
  are separate PRs.
- `seenop.go`: KyIdentity seen-heads record operations. `SeenOpMessage` builds
  `domain|op|origin|sub|generation|fields…` (no empty part, `|` or line break; generation
  ≥ 0) and `SeenResetOp` signs `reset` at a generation ≥ 1 over the hex SHA-256 of the
  identity's own signing key, under `SeenOpDomain`. `testdata/seen-reset-op.json` is the golden
  vector KyIdentity's `TestKyDriveSeenResetOpVerifies` reads too; regenerate it with
  `KYDRIVE_UPDATE_SEEN_RESET=1` and copy it to KyIdentity `internal/api/testdata/` in the same
  change (`TestSeenResetOpVector`).
- `stream.go` seals and opens revisions of any size in bounded memory. `BeginSeal` and
  `BeginOpen` apply the same checks as `SealRevision` and `ReadRevision` (they share
  `revisionKey`). Sealing signs nothing: `SignRevision` signs the manifest for the feed's head when it is
  sent, and again after a conflict, over the same ciphertext. It refuses with `ErrRekeyed` when the vault has
  another key by then (or, for a version from an editor, other members: seal again), and with
  `ErrRevisionTaken` when the file has that version already or takes none. The opener's `End` refuses unless the whole ciphertext's size and
  SHA-256 equal the manifest. The opener runs age in a goroutine fed over channels, so it never
  waits on a JavaScript event.
- `random.go` (`OpenRandom`) opens a downloaded revision for reads at any position. It takes the
  `Tree` itself and refuses unless that is confirmed and records this exact manifest, then checks the whole
  ciphertext's size and SHA-256 before it returns a reader. The caller keeps the ciphertext where nobody
  else can write, and decides before each read whether access still stands.
- `ChangeMembership` takes `Role` for `add` (default editor) and the `role` action, which
  rotates the key as `vault.Kind.Verify` requires.
- `HistoryInput.Kind` is what the caller opens the vault as, never the server's word. It has no
  default, and a history signed for the other kind is refused before a floor, a pin or a record is
  touched. `vaulttest.Config.Kind` is the same for a device (`kind/` scenarios).
- `CreateVault` takes the vault's kind; an open vault has that kind (`Session.Kind`), and `ChangeMembership` and `Rekey` sign for it. In a `People` vault `add` and
  a higher role need `Clicked`, the fingerprint of the key shown beside the person the manager
  chose: no code may fill it in from a server's list.
- `CreatePeopleFolder` makes the first record of a people folder and its `vault.FolderName` together;
  `RenamePeopleFolder` signs a new name against the open head, and `OpenFolderName` opens one only
  when a manager in the verified history signed it (`foldername_test.go`). `FolderName` reads the name
  of a folder beside the open one, from its verified history without a checkpoint: for a list only.
  `vaulttest/people.go` has the conformance scenarios of such a folder.
- `released.go` checks the served state of a released workspace (rollback spec §5.4) with every signature, hash and
  chain. It tolerates one thing, a state older than the pin, the record or the witness's checkpoint, and refuses
  the same sequence with another hash and a witness that is behind. It returns nothing to store. Never use it
  for an ordinary open. `vaulttest/released.go` has its servers.
- `verifyHistory` looks up each pair of person and key once per call. Every record names all
  members, so doing it per record made 97 records of up to 49 members cost 0.8 s in WebAssembly,
  not 0.14 s.
- `vaulttest/` is the rollback-protection conformance suite (spec §8). `Generate` builds the
  scenarios from this package's own signing API with checkpoints signed at that moment
  (`vault.SignCheckpoint`). Each scenario is the device's stored `State`, what the servers serve
  per step (`Served`) and exactly what the device must show, send and store (`Want`): `Check`
  compares the result, KyIdentity's record after the step and the whole stored state (the
  generation floor included), and a refusal must leave storage unchanged but for a floor its
  verified read raised. Returned restarts must verify as the served feed's next
  entry. `Run`/`Play` drive a `Device` (a new app start per step) over a `Transport`;
  `ServedTransport` plays KyIdentity's seen-heads PUT (If-Match, scripted 412s, lost responses,
  outages) and the seen-heads witness, which it signs for with the fixture's test key.
  `Config.ReadOnly` (the page of an export-only sign-in) makes it refuse and show the same without
  sending or pinning anything; writes stay held (`TestReadOnlyDevice` plays every open beside an
  ordinary device).
  `Reference` is this package as a device over a `Storage` (`MemoryStorage`), with the browser
  key names: it stays closed whenever the record cannot be read fresh (no equal-pin exception,
  and no intent is reconciled), publishes before display (§4.4), saves a cancelled write to its
  list, publishes the evidence to the record and only then deletes the intent (evidence alone,
  slots unchanged, when the feed already holds the write, on that open or a later one that
  refuses the feed for it), records the vault's hold, never the head alone, when the record cannot take the evidence or
  its own list is full (`TooManyCancelled`, or `AccountTooManyCancelled`; writes held), keeps a
  hold the record carries (`VaultHeld` read-only, `PastHold` past it), records a
  cancellation KyIdentity refuses with `409 seen_heads_full` (`PutFull`; `SeenServed.Quota` models
  the retained bytes, an older log a stale pin keeps included) before it treats the vault as held,
  since another device would otherwise accept the cancelled write once space is freed: it claims
  KyIdentity's cancellation reserve (`PutSeen`'s `reserve`, `SeenQuota.Reserve` and `HoldReserve`),
  first for the evidence alone (or the vault's hold past a cap, `ReserveEvidence`),
  then for one entry holding every vault (`ReserveHold`), after which no cancellation needs space;
  a hold moves no head but the cancelling vault's, to the head the open verified; `Want.Reserved` checks the claims. No vault opens against a KyIdentity whose reads name no
  reserve tiers (`Transport.SeenHeads`'s `reserve`, `SeenServed.NoReserve`, `ReserveMissing`). Evidence published
  after the feed is refused falls back to the vault's hold past a cap, as at cancel time. A spent reserve
  refuses the claim: nothing is recorded and the device is held, not broken (`RecordFull`: the
  intent and list stay, the head shows read-only only when the record already holds it), refuses a vault the record has no room
  for (`TooManyVaults`; `Usage` is the check before creating one), checks the feed again against every record it re-reads
  while publishing a head (another device's entry may hold newer heads or evidence) and asks
  again for any restart that now covers a floor (`AckRequired`, nothing saved), re-anchors after a seen-heads witness
  restore, asks for per-device acknowledgements (§5.2), and never pins a head the record does not
  hold. It keeps KyIdentity #473 §7.5's generation floor (`State.SeenGeneration`): refuses a
  served generation below it, signs writes with the served one, sends it on every read, and
  stores the higher one as soon as a read verifies, before any feed check (step 4), a gap or
  cut-short start it may take included, before that start is sent; it
  routes `410`/`404` answers (`SeenAnswer.Gone`, KyIdentity S1) as step 3, starting the next
  log only without a record pin, with `new_log_required` and a key it holds; and `Recheck`
  (`ActionRecheck`) drops the record pin alone. `recovery.go` holds those scenarios (`restore/`,
  `discard/`, `generation/`, `reset/account-cap-recovers`); `SeenServed.Compacted` and
  `NewLogRequired` model KyIdentity after a discard or reset.
  An empty `Config.SeenWitnessKey` is the launch configuration (`SeenRead.Launch`). A
  scenario may have a `Second` device of the same account; each `Step.Device` names who starts,
  and `SeenServed.FromPrevious` carries KyIdentity's record from the last step that served one.
  `Generate` adds a `launch/` copy of every scenario that opens or restores.
  It is also the web client's device: `cmd/vault-browser` runs it over the page's `localStorage`.
  `Config.Recovery` passes members' recovery chains to history verification; `Result.Session`
  and `Result.Tree` (not serialised) are what an open showed. `RestartByLink` finds the restart an `ack_required` names, and `OpenAcknowledging` acknowledges
  only the restart hashes the user was shown (`TestAcknowledgementIsForTheRestartShown`).
  `forge.go` is a test-only record signer for entries the writer refuses (floor drops, early
  rollovers); `TestForgeMatchesWriter` keeps its encoding in step. `cmd/vault-conformance`
  exports the fixtures as JSON for clients outside Go; they expire with the checkpoints
  (5 minutes) and hold throwaway private keys. Add a scenario for every new refusal or floor;
  `TestSuiteCatchesMissingChecks` must fail a named scenario when a check is dropped.
- Keep crypto portable between native Go, Android and WebAssembly. Use the protocol in
  `internal/vault`, age hybrid recipients and `ky-primitives/hybridsig`.

## Verification

- `go test -race -count=1 ./pkg/vaultclient/... ./cmd/vault-conformance`
- CI runs `./pkg/vaultclient/...` through `go_js_wasm_exec` with `GOOS=js GOARCH=wasm`.
- CI builds `./pkg/vaultclient/...` with `GOOS=android GOARCH=arm64` and fails when it holds SQLite.
