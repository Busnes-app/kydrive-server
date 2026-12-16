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
  `SignFeedRestart` (managers) acknowledges the loss up to the witness's head, or up to the
  manager's pin when the checkpoint carries `restored_ms`, into the epoch the caller names (the
  first the witness does not know, via `FeedLog`; at most 64 ahead, skipped epochs lost whole). A restart verifies only from a
  manager at a verified membership head, with `From` equal to the computed head.
- `stream.go` seals and opens revisions of any size in bounded memory. `BeginSeal` and
  `BeginOpen` apply the same checks as `SealRevision` and `ReadRevision` (they share
  `revisionKey`); the sealer signs only if the document (head, generation, checkpoint age) is
  unchanged at `End`, and the opener's `End` refuses unless the whole ciphertext's size and
  SHA-256 equal the manifest. The opener runs age in a goroutine fed over channels, so it never
  waits on a JavaScript event.
- `ChangeMembership` takes `Role` for `add` (default editor) and the `role` action, which
  rotates the key as `vault.VerifyRecord` requires.
- Keep crypto portable between native Go and WebAssembly. Use the protocol in
  `internal/vault`, age hybrid recipients and `ky-primitives/hybridsig`.

## Verification

- `go test -race -count=1 ./pkg/vaultclient`
- CI runs the same tests through `go_js_wasm_exec` with `GOOS=js GOARCH=wasm`.
