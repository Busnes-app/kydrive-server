# Every workspace is a vault (web)

Date: 2026-12-04. Status: built in this change, agent-written (Claude Opus 5.5); no human has
reviewed it. It applies whole-drive E2E (`2026-11-28-whole-drive-e2e-decisions.md`) to the web
app: My files and every shared workspace open as a vault in the browser.

## Owner decisions applied

- D13 as amended on 29 Nov: the web app may decrypt without the extension, with the persistent
  notice "Code not verified: you're trusting Zentri's server for this page." The web app names
  the suite from the brand catalogue, so it now reads "Krotri's server" (renamed 2 Dec).
- D14: start empty. A workspace becomes a vault only while it holds no plaintext files or
  folders; there is no migration.
- §6 Groups A and the 4 Dec owner decision: a manager's client expands a group workspace into
  its members and wraps the vault key to each (member re-wrap). The Enterprise Key Steward stays
  off until KyIdentity and KyVerify ship it; the server refuses any Steward configuration.

## Trust in this mode

The page, its WebAssembly and the witness public key all come from the KyDrive server, so a
browser without the extension trusts that server's code, as the notice says. The server still
never receives a plaintext file, a plaintext name, the account's private keys, the passphrase or
the recovery key. Browsers reach the witness through a narrow KyDrive relay because the release
CSP is fixed per release (`connect-src 'self'`); the client verifies every checkpoint against the
witness key, so the relay can delay or withhold checkpoints (uploads then block) but cannot forge
one. With the extension, the extension's own pins replace the server-supplied ones (later work).

## Server interface

- `KYDRIVE_VAULT_WITNESS_URL`: the witness's HTTPS origin (loopback HTTP in development). Without
  it the web vault is off.
- `KYDRIVE_KEY_STEWARD`: unset or `off`. Any other value refuses startup: the Steward is not built.
- `GET /api/vault/config` (session): `{"enabled": bool, "witness_key": "<base64>",
  "origin": "<app origin>", "steward": false}`.
- The browser device: with both vault keys set, the app's own origin is the vault browser origin
  (the separate staging origin `KYDRIVE_VAULT_BROWSER_ORIGIN` stays test-build only). It links with
  the existing PKCE approval (`platform: "vault-browser"`, `redirect: "<origin>/"`), exchanges the
  code at `POST /api/vault-browser/token` and signs every vault request. The recovery routes accept
  it too; any other `Origin` is still refused.
- Witness relay: `GET` and `POST /api/vault-witness/{log}` forward to `<witness>/v1/logs/{log}`,
  only for a signed vault device, with bounded bodies, a timeout and no redirects.
- `PUT /api/vaults/{id}/workspace` `{"workspace": "<id>"}` (signed device) binds a fresh vault to a
  workspace: the caller manages both, they share an org, the workspace has no vault and no files
  or folders (any state), and the vault has no versions, uploads or checkpoints. The vault's quota moves to
  that workspace. One vault per workspace, for good. Audited `vault.bind_workspace`.
- Workspace JSON (`GET /api/drive/workspaces` and the personal workspace) carries
  `"vault": "<id>"` once bound.
- `GET /api/vaults/{id}/workspace-members` (signed device, a vault member): the accounts entitled
  to the bound workspace with their workspace role, groups expanded:
  `{"workspace": "<id>", "members": [{"user_id", "name", "role"}]}`.
- For a bound vault the server refuses a membership record that adds anyone not entitled to the
  workspace, or gives a member a vault role above their workspace role. A member who has lost
  workspace access is refused every ciphertext, tree and editor route at once (records stay
  readable), until a manager's client removes them and rotates the key. A member demoted below
  workspace editor loses editor room and checkpoint writes at once, even through an unexpired
  edit grant; reads stay.
- A bound workspace refuses every plaintext upload path and every plaintext folder name (new
  folder, folder rename or move; 409, "This workspace is end-to-end encrypted").
- `GET /api/settings` (public tier, before sign-in) carries `"e2e_only": true` on a hosted
  (multi-tenant) drive, which refuses every plaintext content route with 403 `e2e_only`
  (`internal/api/hosted_plaintext.go`). Single-tenant answers never carry the field.

## Browser adapter (`cmd/vault-browser`, `kyDriveVault`)

The existing actions stay. New ones:

- `recoveryCreate` → `{recovery, upload, sealed}`: a new recovery key (shown once, never sent),
  the `POST /api/vault-recovery` body registering it with the encrypted copy, and both sealed to
  the account's own key. `recoveryCreate {Sealed}` returns the same key and registration again,
  so the web app keeps `sealed` until the server acknowledges it and resumes after a lost reply
  (the server accepts the same registration twice). `recoveryCreate {Sealed, Rotate}` makes a new
  recovery key and the `rotate` record that puts it in place of that one, sealed the same way.
- `lock`: sign-out. The adapter forgets the account, device key, identity, open vault and
  streams; nothing signs or decrypts until `unlock`.
- `recoveryRestore` `{Recovery, Upload, Passphrase}` → the sealed browser key: opens the copy
  with the recovery key on a newly linked browser.
- `changeMembership` takes `Role` for `add` and the `role` action.
- `safetyNumber {A, B}` → sixty digits: ky-primitives' shared v1 safety number
  (`kt.SafetyNumber("kydrive", …)`, ky-transparency D5) over two hex vault key fingerprints, in
  either order. Display only: it never accepts a key or changes a pin.
- `treeReset {Vault}`, `treeVerify {Entries}` → `{head, cursor}`, `treeList {Parent}` → items with
  opened names, `treeChange` (a `TreeChange`) → the signed statement.
- Streaming revisions: `sealBegin {File, Number}` → handle; `kyDriveVaultBytes("sealWrite",
  handle, bytes)` → ciphertext; `sealEnd {Handle}` → `{manifest, tail}` (signed over the whole
  ciphertext's size and SHA-256). `openBegin {File, Number, Manifest}` → handle;
  `kyDriveVaultBytes("openWrite", handle, bytes)` → plaintext; `openEnd {Handle}` → the last
  plaintext, only after the whole ciphertext matched the signed manifest. `openBegin` opens only
  the manifest the verified tree records for that file and number, so an older, validly signed
  revision the server sends instead is refused. `streamClose {Handle}` frees a stream a caller abandons (a failed
  read or network error). A caller discards
  everything it got from a handle whose `openEnd` failed.

## Web app

- The vault WebAssembly is an asset of the main bundle, fetched with its SHA-384 integrity, which
  the integrity-checked entry script carries; the release CSP adds `'wasm-unsafe-eval'` only.
- A browser key is created once per browser, sealed under a passphrase in local storage, and
  enrolled; the recovery key is shown once. A second browser links and restores from the recovery
  key. Each session unlocks with the passphrase.
- Opening a workspace with no vault: its manager's client creates a vault and binds it; anyone
  else is told a manager must open it once. A workspace that still holds plaintext files stays
  as it is (start empty, no migration).
- A manager's client reconciles a group workspace on open: it adds entitled members who have
  enrolled keys, changes roles, and removes (rotating the key) members who lost access.
- Files and folders list from the verified feed; uploads seal in the browser and use the vault's
  resumable sessions; downloads ask for the version the verified tree names, decrypt in the
  browser and are saved only after verification.
- An upload batch, its retries and every tree change belong to the vault shown when they began:
  the session refuses them once another vault is open, and a batch stops when its workspace is
  left.
- Opening a vault passes the public recovery chain (`GET /api/vault-recovery/{user}/records`,
  every page from the first key the log pins) of each member whose current key differs from a
  key the log pins, so a member's key replacement does not stop the others opening it.
- A checkpoint of a newer membership head (another manager changed the members) reopens the
  vault and reloads the tree; the Refresh button does the same.
- Sign-out locks the vault first. A key enrollment or recovery registration cut short is
  finished at the next unlock, with the same recovery key.
- Hosted (`e2e_only`): a workspace with a role opens only in the vault view. With the vault
  off the drive says encrypted files are unavailable right now; a workspace that holds
  plaintext files says so, with no upload, download or new document. Shared with me lists and
  organises (new folder, rename, trash) but offers no download, editor, upload or new
  document. The share dialog has no guest links and Server settings no guest link policy. The
  guest page (`/g/`) and the whiteboard editor say they are not available and request nothing
  else. Single-tenant is unchanged.

## Clients on hosted drives

Every client reads `e2e_only` from `GET /api/settings` (public, so before sign-in) and, when
it is true, never calls a refused route; a 403 with `"code": "e2e_only"` from an older server
means the same. For the Android client that means:

- Uploads: replace `POST /api/drive/workspaces/{id}/uploads` and the resumable
  `POST /api/drive/workspaces/{id}/upload-sessions`, `GET`/`PUT`/`DELETE
  /api/drive/upload-sessions/{sid}` and `POST .../complete` (camera and share-sheet uploads,
  background resume) with sealed vault uploads: `POST /api/vaults/{id}/files/{file}/uploads`,
  then `/api/vault-uploads/{sid}` (`PUT` ranges, `GET` status, `POST .../complete`, `DELETE`).
- Opening, previewing, offline copies and "save to device": replace
  `GET /api/drive/files/{id}/download` with `GET /api/vaults/{id}/files/{file}/versions/{revision}`
  for the version the verified tree names, decrypted on the device.
- Listing and file actions inside a vault workspace come from the vault feed and tree
  (`/api/vaults/{id}/feed`, `/tree`, `/items/{item}`), not the plaintext file list.
- New document or whiteboard (`POST /api/drive/workspaces/{id}/documents`): hide it; encrypted
  documents come with the CryptPad work.
- Guest links (`GET`/`POST /api/drive/{files|folders}/{id}/guest-links`) and any handling of
  `/g/` links (`/api/public/links/view|download|upload`): hide them; the E2E public links of a
  later change replace them.
- Shared with me: plaintext shares have nothing to download on hosted; show the list without
  open or download until shares of vault items exist.
- Show the server's `e2e_only` message instead of a generic error when a refused route still
  answers 403.

## Not in this change

- The CryptPad editor inside the main app: the release CSP is fixed per release
  (`frame-src 'self'`), and CryptPad needs two deployment-specific origins. How a release-pinned
  policy admits them needs a decision (KyVerify manifest and the extension design).
- Linking a browser from a desktop by QR; the extension's own key store and pins.
