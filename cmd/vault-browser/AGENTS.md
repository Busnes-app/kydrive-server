# Vault browser WebAssembly

## Purpose
Own the vault WebAssembly adapter (`kyDriveVault`, `kyDriveVaultBytes`). Under D13's 29 Nov
amendment it also ships inside the main web app, which shows the persistent unverified-code
notice. The separate-origin site in `deploy/vault-browser` stays staging-only (Q13). The
actions are the contract in `docs/superpowers/specs/2026-12-04-workspace-vaults.md` (Browser
adapter). Put client protocol changes in `pkg/vaultclient`.

## Local Contracts
- Use the existing age hybrid identity and vault signature and checkpoint implementations.
- The browser encrypts private key material before local storage. Publish only public keys,
  signed requests and encrypted vault state.
- Verify the genesis fingerprint from the trusted invitation, each membership transition,
  and the pinned witness checkpoint before unwrapping. Removal rotates the recipient and
  carries the prior generation encrypted to the new one.
- Verify revision signers against their historical membership and editor binding signers
  against the current head. Refresh a checkpoint only after verifying the same head with
  the pinned witness. The runbook owns staging scope and hosting.
- Serve the plaintext revision cap from WebAssembly. Check the encrypted size before signing.
- Revision bytes go through `kyDriveVaultBytes` with `js.CopyBytesToGo`/`CopyBytesToJS`, never
  base64. Handles are small integers, at most `maxStreams`; an error, `End`, `closeVault` or
  `unlock` frees them. A caller discards all plaintext from a handle whose `openEnd` failed.
- `xwingGenerate` and `xwingOpen` are the keyring handoff's X-Wing adapter (`ky-ui` `keyring`): a fresh pair, and a packet opened with a seed, info and AAD. The seed stays in the page for one sign-in. `TestXWingForKeyringHandoff`.
- `recoveryRestore` restores only the linked account's copy and seals it like `createKey`.
- The feed log: `treeFeed` returns the current epoch's head, the epochs the feed holds and their
  logs plus the next one's, `treeFeedLog` names one epoch's log, `treeCheckFeed` takes a
  `vaultclient.FeedCheck` and returns the head to pin, and `treeRestart` signs a manager's
  restart into the given epoch. `treeList`, `treeChange` and `openBegin` refuse a
  tree `treeCheckFeed` has not confirmed since its last `treeVerify`.

## Verification
CI runs `./pkg/vaultclient` and `./cmd/vault-browser` tests through `go_js_wasm_exec`.
`safetyNumber` runs `testdata/safety-number.json`, a copy of ky-primitives' `kt/testdata` vectors that
`safety_native_test.go` keeps byte-identical to the pinned module; copy it again after a bump.
Run the browser acceptance in [Vault integration](../../docs/VAULT-INTEGRATION.md).
