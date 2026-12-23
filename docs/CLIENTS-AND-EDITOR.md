# Clients and editor

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

WebDAV, app passwords, AI agents over MCP and folder zip downloads were removed under
whole-drive end-to-end encryption (`docs/superpowers/specs/2026-11-28-whole-drive-e2e-decisions.md`,
decisions 3A, 5A and 14A); their routes answer 404.

Server search, previews and thumbnails were removed under whole-drive end-to-end encryption
(`docs/superpowers/specs/2026-11-28-whole-drive-e2e-decisions.md`, decisions 1A and 2A): each
client searches and previews what it holds, and the routes answer 404.

## Linked computers

The KyDrive desktop app ([kydrive-desktop](https://github.com/Busnes-app/kydrive-desktop), in development) keeps chosen workspaces in a local folder. Choosing **Link** in the app opens KyDrive in the browser; after the usual sign-in, the user approves the computer by name. The app receives its own credential, kept in the computer's keychain, and never sees a password. Shared with me is not synced yet.

**Phones** link with KyDrive for Android ([KyDrive-for-Android](https://github.com/Busnes-app/KyDrive-for-Android), in development). **Settings → Phones & apps → Devices → Link a phone** asks the user to confirm it's them, then shows a QR code that works once, for two minutes; the app scans it and gets the same kind of credential as a computer. Anyone who scans the code first gets that credential, so the dialog names the phone that used it, with **Revoke**.

- **Settings → Phones & apps → Devices** lists linked computers and phones with their last use, at most 20 per user. **Revoke** stops one at once. Its dialog offers *Also remove KyDrive files from this computer*: the files go the next time the computer reaches KyDrive, edits that never uploaded move to an `Unsynced` folder, and a computer offline for 30 days is never told. It is not a guaranteed remote wipe.
- **Server settings → Computers** (administrators) sets whether that box starts checked, on by default, and can lock it with *Users cannot change this*.
- For the app: the token exchange (`POST /api/devices/token`) also returns the account's immutable `user_id`, and `GET /api/drive/device` with the computer's credential answers `{user_id, user}`, so the app can tell which account a stored credential belongs to. `PUT /api/drive/folders/{id}/trash` takes the change-feed `head` the app last saw and answers 409, trashing nothing, when the folder or anything still in it was changed, added or moved in since; without `head` it trashes as before.
- **Signing out everywhere disconnects devices.** When you choose **Sign out other sessions** in KyIdentity, change or reset your password there, or an administrator revokes your sessions, every computer and phone you linked up to that second stops syncing and must be linked again. A link counts from when you last signed in or confirmed it was you before approving it. Files on a computer stay where they are, including changes that have not been uploaded yet; link it again to continue. KyDrive for Android keeps no files on the phone; an upload that is still running stops, and the original stays where it was. Signing out of one browser never disconnects a device. Accounts with a local KyDrive password: changing it disconnects devices too.
- **Signed requests.** The token exchange requires `publicKey` (a P-256 key in SPKI DER, std base64), and the app must sign every request with that key; the credential alone is refused, so a stolen one is useless without the device. Generate the key in the platform's keystore before redeeming the code. The message, headers and body rule are in `internal/api/devicesig.go`, with a golden vector in `internal/api/testdata/device-signing-v1.json`. An app linked before signing gets 401 `{"error":"device_key_required"}` and must be linked again; revoked, it is still told to wipe.
- **TLS pin rollover.** The token exchange and `GET /api/drive/device` also return `identity_key`, the server's long-term Ed25519 public key (std base64). An app that pins the TLS leaf it linked over can, after a certificate renewal, fetch `GET /api/devices/tls-pin` (no credential, system trust) and repin only when `signature` verifies over `kydrive-tls-pin/1\n<host>\n<pin>\n<issued_at>` with that key, `host` is the server's lowercased host, and `pin` (`sha256/<base64 SHA-256 of the SPKI>`) is the leaf it was actually served. Golden vector: `internal/api/testdata/tls-pin-v1.json`. The route answers 503 when `KY_APP_URL` is not `https` or the server cannot read its own certificate through system trust (a private CA, or no hairpin route to its public name); the app then keeps its pin and asks for a re-link. The key is in `data/identity.key` (or `KYDRIVE_IDENTITY_KEY_FILE`) and in every backup; deleting it makes every pinning app re-link at the next renewal. Operators should mount the reverse proxy's certificate read-only and set `KYDRIVE_TLS_CERT_FILE` to it (PEM, leaf first): the server then signs only that certificate's key. Behind a front with no certificate to mount (Cloudflare Tunnel), set `KYDRIVE_TLS_PIN_PROBE=true` instead: the server then signs whatever certificate its own probe of `KY_APP_URL` reaches, which someone on the server's network path holding a trusted certificate for the same name could exploit. With neither, the route answers 503 and apps re-link at each renewal.
- A computer's credential syncs files only: it cannot share, create links, change grants or create other credentials. It stops when the account is deactivated and after 90 days unused.


## Editor

Euro-Office is removed (whole-drive E2E decision 10, 28 Nov 2026): its editor page, its sign-in-bound editor sessions, the `KYDRIVE_EDITOR_*` settings and its viewing copies are gone, and their routes answer 404. In the web app a whiteboard (`.excalidraw`) opens in the whiteboard editor; every other file downloads. Office documents are edited in CryptPad by signed clients, on encrypted vault versions ([VAULT-INTEGRATION.md](VAULT-INTEGRATION.md)). The tables Euro-Office used (`drive_editor_sessions`, `drive_editor_documents`, `drive_editor_saves`, `drive_view_copies`) stay unused until a later schema version drops them.
