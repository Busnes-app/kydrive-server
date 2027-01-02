# Vault client for phones

## Purpose

The vault client a phone app embeds, bound with gomobile. It wraps `pkg/vaultclient` and
`vaulttest.Reference`, the device the web client runs too, and adds the requests, the sign-in and the
opened files.

## Ownership

- `signin.go` — one sign-in through the browser (KyIdentity `docs/KEYRING.md`) and the identity it opens.
- `account.go`, `floors.go` — the signed-in account and its safety record.
- `check.go`, `history.go`, `feed.go`, `record.go` — one check of a workspace against the server and KyIdentity's
  account record.
- `host.go` — signed requests, waiting after `429`, and the answers that end a link.
- `vault.go` — a confirmed workspace: lists, versions, open files.
- `write.go` — personal encrypted workspace writes: folders, rename, move, trash/restore and streaming resumable file uploads under durable write intents and vault turns.

## Local Contracts

- Go decides what is genuine; the app never does. The app stores what it is given, sends requests, holds
  the device key and shows answers. Whatever the app must not get wrong belongs here.
- Exported functions use only what gomobile binds: `string`, `bool`, `int`, `int64`, `[]byte`, `error`, this
  package's types and interfaces. gomobile drops anything else without an error, so CI refuses a skipped
  function or method. Everything else crosses as JSON; the exported structs with `json` tags describe that JSON.
- Every exported function that can fail turns a panic into an error (`caught`): a panic would end the app.
- An `error` from `Client.Check` means that no check was made. It proves nothing about the workspace or the
  link, and the app deletes nothing for it. What a check found is `Outcome.Code`.
- `CheckOwn` is the only check for what the server calls the account's own workspace. The first record must be
  signed by this account: `not_own_workspace` otherwise, and `own_key_unproven` when it was an earlier key and no
  verified recovery chain leads from it to the key this phone holds. The records don't name the workspace, so
  the outcome stays `Reduced`, a question, until `ConfirmReduced`, also when the record or the phone knows the
  vault already. The founder, the members' keys and which vault it is are pinned by that answer and not before.
  The heads the check saw are kept at once, on the phone and in the account's record, where the vault
  takes one of its 256 places for good (spec §4.4, known limit 4).
- `device_revoked` is reported only when `GET /api/drive/device` and `GET /api/vault/account` both say it, and
  `Outcome.Wipe` only when both ask for it. Every other code, `device_wipe_pending` too, deletes nothing.
- `sign_in_again` is the outcome also when KyDrive itself refuses a request because the sign-in is over. Like
  `device_clock` it never hides a refusal of the workspace or an answer about the link.
- One check is bounded: `Host.Do`'s `limit` per answer, and the total bytes, time and feed entries in
  `host.go` and `feed.go`. Past a bound the check is an error, also where a missing answer is allowed. The app
  stops reading a body at `limit`; the library checks it again.
- A `Vault` exists only after a check that passed, and `Vault.OpenFile` takes a version only from its
  confirmed feed. Never export an opener without that.
- Personal encrypted writes (`CreateFolder`, `RenameItem`, `MoveItem`, `SetTrashed`, `UploadFile`) always
  check the vault as the account's own (`CheckOwn`), refuse while `Reduced`, `Held`, or non-`OK`, acquire a
  vault turn, durably record a `WriteIntent` in `Floors` before sending any feed write, never sign or expose
  `Purge`, and re-verify via `CheckOwn` after the write (`HoldsOp` / `Holds`). `UploadFile` streams plaintext
  to a temporary ciphertext file in bounded memory (`64 KiB` seal buffer, `8 MiB` chunks) and always removes
  the temporary file and cancels unfinished upload sessions on failure or cancellation.
- `Floors` is stored whole and durably before a check shows anything, and one check's changes together. What
  cannot be read is an error, never an empty record. It outlives a sign-out and an erase, and holds user IDs
  and key fingerprints of members and no names or file contents.
- Several `Account`s of one process may share a `Floors`; two processes may not. Every write goes through
  `floors.change`, which refuses when the store holds something else than this account read last. Only
  `Client`'s operations refresh, before they read anything, and they start again when they were overtaken.
- `Trust` is compiled into the app. A server's values never replace it.
- `SignIn` keeps the keyring's key nowhere and clears it after use. `Land` ignores a link without this
  sign-in's `state`: any app can send one. `Identity`, a landing without a code and `Close` end it for good:
  the next try is a new `SignIn`.
- Whatever uses the account's identity runs between `Account.begin` and `end`. `Account.Close` clears it once
  the last of them is done, closes every open `File` and takes the keys from every `Vault`, whoever holds them. A
  new kind of object with keys is noted with its `Account` in the same way; an `Outcome` carries none.
- A phone is a full device in the account's record: it writes its own entry on its first check. The app
  keeps its device ID across sign-outs.

## Verification

- `go test -race -count=1 ./pkg/vaultmobile` — includes the `vaulttest` conformance suite over this package,
  and `testdata/keyring.json`, the keyring vectors of `ky-primitives`.
- `go test -run TestPhone ./internal/api` — the client against the real handlers.
- CI builds the package for Android without SQLite and runs `go tool gobind` for skipped functions.
