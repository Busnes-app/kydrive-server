# Vault browser WebAssembly

## Purpose
Own the vault WebAssembly adapter (`kyDriveVault`, `kyDriveVaultBytes`, `kyDriveVaultAsync`,
`kyDriveVaultFeed`). Under D13's 29 Nov
amendment it also ships inside the main web app, whose Settings → Files says whom a browser
trusts for its code. The separate-origin site in `deploy/vault-browser` stays staging-only (Q13). The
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
- `createVault` takes `{ Kind }` and signs nothing without it. `verifyHistory` and `openVault` take
  the `Kind` the page opens the vault as, the async actions the same in `Config.kind`; a vault signed
  for the other kind is refused. `vaultKind` answers the open vault's kind, for the page's rules
  about members.
- `createPeopleFolder` (`Name`) answers `{ record, name }` to send together, `renamePeopleFolder` a new
  signed name for the open one, and `folderName` (`openVault`'s input and `Name`) the name of a folder
  that isn't open, which stays closed. `changeMembership` passes `Clicked` on (`TestPeopleFolderActions`).
- `xwingGenerate` and `xwingOpen` are the keyring handoff's X-Wing adapter (`ky-ui` `keyring`): a fresh pair, and a packet opened with a seed, info and AAD. The seed stays in the page for one sign-in. `TestXWingForKeyringHandoff`.
- `keepKey` seals the account's key from an earlier link's sealed key under the browser's new link,
  for a server that no longer knows the old one, only for the same account (`TestKeepKey`).
  `replay` returns `Session.Replay`'s batches for the server's head, once `openVault` opened the
  records this browser kept.
- `recoveryCreate` with `Rotate` follows the pending record it is given (`Sealed`) with a new recovery key.
- `recoveryRestore` restores only the linked account's copy and seals it like `createKey`.
- The feed log: `treeFeed` returns the current epoch's head, the epochs the feed holds and their
  logs plus the next one's, `treeFeedLog` names one epoch's log, `treeCheckFeed` takes a
  `vaultclient.FeedCheck` and returns the head to pin, and `treeRestart` signs a manager's
  restart into the given epoch. `treeHolds` takes a manifest and tells
  whether the tree has exactly that version, placed or not; `treeHoldsOp` takes a statement
  `treeChange` signed and tells whether the feed holds exactly that one. `signRevision` takes the unsigned manifest `sealEnd` returned and signs it for the
  confirmed head, or answers `rekeyed` (seal again). `treeVersions` lists a
  file's versions that are not purged, newest first. All of these, `treeList`, `treeChange`, `signRevision` and
  `openBegin` refuse a tree `treeCheckFeed` has not confirmed since its last `treeVerify`. A listed file's `size` is
  the plaintext size of its latest version, worked out from the verified manifest's ciphertext
  size (`vaultclient.PlainSize`); no server field carries it.
- `localSeal` (`Vault`, `Device`, `Note`) and `localOpen` (with `Sealed` for `Note`) seal and open a
  note the page keeps for itself (`vaultclient.SealLocal`).
- `kyDriveVaultFeed(vault, device, bytes or null)` (`stored_js.go`): null seals the feed the last
  check left (`browser.kept`) for the page to store, bytes open one an earlier page stored as
  `browser.kept`, unconfirmed, for the next `rollbackOpen` to continue (`vaultclient.SealFeed`,
  `OpenFeed`). Refused while a check runs, without an open vault and for another vault; empty
  bytes when the feed is too large to store. The page decides when, and where it is stored.
  `treeReset` with `Whole` drops `browser.kept` too, so the next check reads the whole feed. `TestWebConformance` reloads the page between all steps this way.
- Rollback protection (`rollback_js.go`, rollback spec §4.3–§5): `kyDriveVaultAsync(action,
  json, transport)` returns a promise of the usual envelope (`clock` in any envelope: the error is
  `vaultclient.ErrClock`, a clock and nothing else). Every action raises `b.vault`'s `Witnessed` to
  the device's, whatever it answered. `rollbackOpen` and `rollbackRestore`
  run `vaulttest.Reference` over `browserStorage` (`storage_js.go`: `localStorage`, every
  `Update` all or nothing, rolled back on a JavaScript exception, and saving every value before
  removing any key, so a page that dies midway keeps an intent and its cancellation both) and `jsTransport` (the page's
  promise-returning methods, awaited from a goroutine). The account, org and keys come from the
  linked account and unlocked identity, never from the page. An open that shows a head (`ok`, or a
  held `too_many_cancelled`, `account_too_many_cancelled` or `record_full`) installs its session and
  confirmed tree as the open vault; anything else leaves an unconfirmed tree. The feed it verified
  stays (`browser.kept`) for the next `rollbackOpen` to continue (`feedFrom`; `Whole` reads all of
  it): `treeKept` says from where, or null, before that run. `closeVault` (unless its `Keep` names that vault, opened again at once), `lock`, `unlock`,
  `rollbackRestore` and every refusal but `behind` drop it. A feed read whole comes in parts: `feed`
  gives the first and `moreFeed` the others, an empty one the end (`vaulttest.FeedParts`). `jsTransport.PutSeen`
  passes `full` (KyIdentity's `409 seen_heads_full`) and `refused` (`403 record_key_refused`)
  through, with the generation the open signs with, and sends the cancellation reserve tier an
  append claims as `reserve` (`seen.ts` sends it, and `seenOp` signs it as an append's fifth
  field, only `evidence` or `hold`); `SeenHeads` sends the generation floor and gets the page's
  `vaulttest.SeenAnswer` (KyIdentity S1's head and key on a `410`/`404`, and `reserve`: `seen.ts`
  answers true only when every page read named both tiers, and the device refuses
  (`reserve_missing`) otherwise). `rollbackRecheck` runs `Reference.Recheck` (the user's
  re-check: the record pin only). `rollbackUsage` runs
  `Reference.Usage` before the page creates a vault (the record against `MaxSeenVaults`; it stores
  nothing), and the synchronous `seenLimits` returns `vaultclient.Limits`.
  `Acknowledge` is the list of restart hashes the user accepted (`OpenAcknowledging`), never a
  yes for whatever restart is served. One call at a time; `closeVault`, `lock`, `unlock` and `treeReset` make a running one's result
  void. `intentCreate` makes a write intent on the shown head (refused while one is stored) and
  returns its storage key, stored form and `KyDrive-Vault-Intent` header; the page saves it
  before sending. `seenSign` signs a KyIdentity seen-heads request with this browser's P-256
  device key over `TokenSHA256`, the hex SHA-256 of the access token KyDrive's relay attaches
  (the page never holds the token; `TestSeenSign`), and `seenOp` an append or pin with the record
  key (KyIdentity `docs/SEEN-HEADS.md`). `seenOp` with `Op: "reset"` and no fields signs the record
  reset that keeps this browser's key (`vaultclient.SeenResetOp`) and returns that key as
  `record_key`, for KyIdentity's `/seen-heads-reset` page (`TestSeenOpReset`).
- `released_js.go` opens a released workspace (rollback spec §5.4) in a browser object of its own, apart from the
  open vault: `releasedOpenBegin`, `releasedList` and `releasedClose` read, nothing there signs, seals or stores.

## Verification
CI runs `./pkg/vaultclient` and `./cmd/vault-browser` tests through `go_js_wasm_exec`.
`TestWebConformance` plays every conformance scenario through `kyDriveVaultAsync` and real
`localStorage`, a two-device scenario with one `webDevice` per device, each with its own storage
swapped into the page for each call: Node has none, so it skips there and `web/browser/vault-conformance.spec.mjs`
runs it in Chromium (`KYDRIVE_REQUIRE_BROWSER_STORAGE=1` makes a missing `localStorage` fail).
After every open it runs the page's read path (`readPath`): the whole tree lists and every
listed file's newest version opens (`openBegin`) exactly when the open showed a head, a held
vault's included, and nothing opens otherwise. `TestWebSeenCost` times an open of
`vaulttest.LargestRecord` (256 vaults, 5632 items, a full local list) through `kyDriveVaultAsync`
against the launch budget, 500 ms per open and 200 MB for the instance, and the same spec checks
the instance's linear memory; `TestWebSeenCatchUp` reports what a device pinned far behind pays.
Both run in Chromium only, as do `TestReleasedInTheBrowser` and `TestWebReadOnly` (`read_only` in the page's config reaches the device).
`safetyNumber` runs `testdata/safety-number.json`, a copy of ky-primitives' `kt/testdata` vectors that
`safety_native_test.go` keeps byte-identical to the pinned module; copy it again after a bump.
Run the browser acceptance in [Vault integration](../../docs/VAULT-INTEGRATION.md).
