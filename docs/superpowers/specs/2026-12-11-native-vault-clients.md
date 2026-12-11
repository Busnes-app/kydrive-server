# Native Vault Clients: Desktop and Android

Date: 2026-12-11.
Status: Proposed design spec (agent-written, Gemini 4 Neon; no human has reviewed it). Awaiting council review and owner approval. **No client implementation code starts until the owner approves this spec.**
Tracks: `ky-launch#12` Lane 4 (hosted Drive launch blocker).
Builds on: [Vault control plane](../../VAULT-INTEGRATION.md), [E2E vault design](2026-11-22-e2e-vault-design.md), [Whole-drive E2E decisions](2026-11-28-whole-drive-e2e-decisions.md), [Every workspace is a vault (web)](2026-12-04-workspace-vaults.md), [Witness rollback](2026-12-06-vault-witness-rollback.md), and `KyIdentity-server` Wave 3 Android keyring spec (`docs/superpowers/specs/2026-12-10-keyring-wave3-native-design.md`, PR `#422`).

**Audited baselines (`origin/<default>`, 2026-12-11):**
- `kydrive-server@f14aada` (`origin/master`)
- `kydrive-desktop@de496d9` (`origin/main`)
- `KyDrive-for-Android@4149cf1` (`origin/main`)
- `KyIdentity-server@1ae724fe` (`origin/master`)

**Out of scope:**
- **Photo backup on Android** — follow-up spec/PR only (not part of this launch blocker).
- **In-app CryptPad live Office co-editing** on desktop or Android — separate work; native clients sync/open/upload exported immutable vault file revisions.
- **iOS Drive client** — post-launch mobile wave.
- **Server-side plaintext-to-vault migration** — owner decision D14 (*start empty*).

---

## 1. Problem and Current Baseline

Hosted multi-tenant `kydrive-server` refuses every legacy plaintext content route (uploads, upload sessions, downloads, blank documents, guest links) with `403 {"error": "...", "code": "e2e_only"}` before authentication (`internal/api/hosted_plaintext.go:12-23`). The web client (`web/src/vault/client.ts`, `web/src/vault/keyring.ts`, `pkg/vaultclient/`) already runs whole-drive E2EE vaults and is the reference implementation. Neither native client can use a hosted drive today:

| Client | Current Auth & Signing | Current File API | Gaps Blocking Hosted Drive |
|---|---|---|---|
| **Desktop** (`kydrive-desktop@de496d9`) | PKCE loopback `/link` (`core/link/link.go:42-109`) → `POST /api/devices/token` → `kyd_` + ML-DSA-65+Ed25519 `hybridsig` (`core/api/sign.go`) + TLS pin in OS keyring (`zalando/go-keyring`, `core/cmd/kydrive-sync/credential.go:22-96`). | Plaintext `/api/drive/workspaces/{id}/{changes,snapshot,upload-sessions,folders}` and `/api/drive/files/{id}/{download,location,trash}` (`core/api/api.go`). | No suite keyring (`#kh=`) handoff; no vault keypair or recovery unwrap; no `pkg/vaultclient` integration; no witness checkpoint or head-pin checks; sync engine expects plaintext server digests/mtimes. |
| **Android** (`KyDrive-for-Android@4149cf1`, `minSdk = 31`) | Browser `ACTION_VIEW` + QR `kydrive://link` → `POST /api/devices/token` (`core/Api.kt:46-50`, `MainActivity.kt:486-613`) → `kyd_` + Android Keystore TEE P-256 `DeviceSigningKey` (`DeviceSigningKey.kt`) + TLS pin in StrongBox/TEE `SessionStore` (`Session.kt`). | Plaintext `/api/drive/*` (`core/Drive.kt:47-180`) + unverified HTTP-range `OpenProvider.kt:48-68`. | Needs Wave 3 `4a`/`4b` keyring `#kh=` hooks (`KyIdentity-server#422`), vault protocol core, witness/pin verification, encrypted upload/download, verified full-ciphertext `OpenProvider`, and `e2e_only` UI gating. |
| **Server** (`kydrive-server@f14aada`) | Web `vault-browser` PKCE + Wave 2 cookie keyring (`internal/api/sso_keyring.go`); `vaultDevice` (`internal/api/vault.go:88`) already accepts non-browser signed `kyd_` devices (`Origin` absent). | Full vault control plane, resumable ciphertext uploads, signed tree feed, witness relay (`GET`/`POST /api/vault-witness/{log}`), recovery envelope (`keyring_envelope`). | Needs Wave 3 `4a` native keyring routes (extended for desktop `loopback_port` + `/auth/desktop/callback`), native vault config on `GET /api/vault/account` (today `GET /api/vault/config` rejects `kyd_` tokens because `internal/api/server.go:577` only checks `kyd_` under `/api/drive/`), and `100-day` `deviceRevokedKeep` + `sso_sid`/`sso_subject` logout revocation. |

---

## 2. Where Each Client Gets Its Vault Key

A KyDrive account's vault keypair (`vaultclient.Identity`) consists of a post-quantum hybrid `age` identity (`age.HybridIdentity`, ML-KEM-768+X25519) and a `hybridsig` signing key (ML-DSA-65+Ed25519). On hosted Krotri, users have **no Drive passphrase and no shown Drive recovery key**: the web client (`web/src/vault/client.ts:140,187-216`) wraps the account's `AGE-SECRET-KEY-PQ-1…` recovery identity in a `keyring/1` envelope (`app = "kydrive"`, `purpose = "recovery"`, HKDF scope `(binding.org_id, binding.user_id)` from KyIdentity — never the local Drive user ID) and stores it in `POST /api/vault-recovery` field `keyring_envelope`. Both native clients therefore obtain the 32-byte `kydrive` suite keyring subkey via `#kh=` from `id.krotri.app` to unlock or initialize the account's vault key with zero Drive-specific prompts.

### 2.1 Android (`KyDrive-for-Android`) — Wave 3 `4a`/`4b` Contract

Android inherits `KyIdentity-server#422` (`docs/superpowers/specs/2026-12-10-keyring-wave3-native-design.md`) steps `4a` and `4b` verbatim, plugged into the Drive vault client below:

1. **Origin pin & App Link pre-flight (`minSdk = 31`):**
   - `minSdk = 31` (`app/build.gradle.kts:91`) guarantees `DomainVerificationManager` and `setUnlockedDeviceRequired(true)`.
   - Compiled-in hosted origins (`https://drive.krotri.app`, and `https://drive.staging.krotri.app` in the `staging` buildType) **pin keyring mode and `e2e_only` ON locally**; an unauthenticated `GET /api/settings` cannot downgrade them.
   - Require **both** `DomainVerificationUserState.DOMAIN_STATE_VERIFIED` (the named constant — never `DOMAIN_STATE_SELECTED` or a bare integer literal) for `<host>` against `https://<host>/.well-known/assetlinks.json` **and** `userState.isLinkHandlingAllowed == true`. If verified but link handling is turned off, stop before calling `/native/start` and offer `Settings.ACTION_APP_OPEN_BY_DEFAULT_SETTINGS`. If not verified (unlisted signing cert, e.g. main F-Droid build), do not send `keyring_pk`; route via existing QR `kydrive://link` to a clear locked screen pointing to official signed builds — never a per-app passphrase.
2. **`#kh=` handoff over allow-listed Custom Tabs:**
   - Generate ephemeral 32-byte X-Wing seed (`keyring_pk`, 1,622-char unpadded base64url) + PKCE `code_verifier`/`code_challenge` (`S256`) in memory. Mirror pending seed only after `POST /api/sso/kysignon/native/start` succeeds and `authorize_url` passes strict origin/parameter validation, wrapped in `noBackupFilesDir/keyring-pending-seed.bin` (StrongBox/TEE AES-256-GCM, AAD bound to `state` and `keyring_pk`, 18-minute TTL).
   - Launch only an allow-listed Custom Tabs browser pinned by `(packageName, signingCertSha256)` via `androidx.browser:browser` (never AppAuth, never unlisted `ACTION_VIEW`).
   - `KeyringCallbackActivity` (`exported="true"`, `singleTask`, `excludeFromRecents="true"`, `noHistory="true"`, `autoVerify="true"` on `https://<host>/auth/android/callback`): ignore mismatched/absent `state` without clearing the pending seed; on match, read `code`, `state`, and `encodedFragment`, strip `intent.data = null` and `setIntent(Intent())`, hand parsed `#kh=` in memory to `KeyringHandoffCoordinator`, and `finish()`.
   - Exchange `{code, state, code_verifier, keyring_pk, device_public_key, device_name}` (never `#kh=`) at `POST /api/sso/kysignon/native/exchange` → server verifies `claims.Keyring.Delivered == true` (else `403 keyring_not_delivered`), mints `kyd_` (`platform = "vault-android"`) via `MintNativeDevice` with `sso_sid` and `sso_subject`, and returns `{token, user_id, user, issuer, sub, org_id, identity_key, ...}`.
   - Claim the 60 s single-use binding via device-signed `POST /api/sso/kysignon/native/keyring-binding` (`KyDrive-Signature` mandatory, `platform == "vault-android"`), verify `binding.{issuer, client_id, redirect_uri, keyring_pk}`, build canonical transcript `H` with a hand-written serializer rejecting lone UTF-16 surrogates (never `org.json.JSONArray`, which escapes `/`), open `#kh=` via BouncyCastle 1.87 X-Wing HPKE Base, and zero `seed` in `finally`.
3. **Vault key creation / restoration & Keystore storage:**
   - **Drop `purpose = "local"` on Android** (Wave 3 §6): Android Keystore replaces browser `localStorage`. Only `purpose = "recovery"` (`keyring/1` over UTF-8 `AGE-SECRET-KEY-PQ-1…`) is used on the wire, matching `web/src/vault/client.ts:140,206-215` byte-for-byte.
   - Cache the 32-byte keyring subkey in `noBackupFilesDir/keyring-subkey.bin` wrapped under StrongBox/TEE AES-256-GCM (`alias = "org.kysecurity.drive.keyring_subkey.v1"`, `setUnlockedDeviceRequired(true)`, AAD = canonical JSON `["ky-android-keyring-cache/1", packageName, issuer, org_id, user_id, client_id, keyring_version, key_version]`).
   - Query `GET /api/vault-keys/{user_id}`:
     - `404` (first client): generate `vaultclient.Identity`, build the recovery registration (`recoveryCreate`), and compute `keyring_envelope = base64(seal("recovery", utf8(recoveryKey)))` **in memory before calling `PUT /api/vault-keys`**. Persist the wrapped `Identity` in `noBackupFilesDir/vault-identity.bin` and the already-encrypted pending `VaultRecovery` JSON (`record`, `copy`, `keyring_envelope` — zero plaintext secrets) in `noBackupFilesDir/vault-recovery-pending.json` first; then call `PUT /api/vault-keys`, verify `GET /api/vault-keys/{user_id}` matches, call `POST /api/vault-recovery` (idempotent on retry with the exact same registration, matching `client.ts:135-148`), and delete the pending file only after `204` succeeds. This guarantees a crash between `PUT /api/vault-keys` and `POST /api/vault-recovery` resumes cleanly without stranding an unrecoverable enrolled key.
     - `200` (existing account): `GET /api/vault-recovery`, unwrap `keyring_envelope` via `open("recovery", ...)`, restore `Identity` from the recovery copy, verify its public half matches `GET /api/vault-keys/{user_id}` before saving. If `keyring_envelope` is missing (legacy non-keyring key on hosted), fail closed with the locked screen — never overwrite or reset an enrolled key.
   - Store the unwrapped vault `Identity` (`age.HybridIdentity` string + ML-DSA-65 and Ed25519 seeds) in `noBackupFilesDir/vault-identity.bin` wrapped under a dedicated StrongBox/TEE AES-256-GCM key (`alias = "org.kysecurity.drive.vault_identity.v1"`, `setUnlockedDeviceRequired(true)`, opt-in `setUserAuthenticationRequired(true)` Settings toggle per Wave 3 D1, AAD-bound to `(packageName, origin, org_id, user_id, key_fingerprint)`). On `KeyPermanentlyInvalidatedException` or missing alias, fail closed, delete the dead cache file, and show one-tap *Unlock with Krotri Account* — never regenerate an account key.
   - Keep `SessionStore`'s `kyd_` + TLS pin under its existing non-unlocked-required Keystore key only for non-E2EE metadata/sign-out; E2EE key unwrapping runs only while unlocked. `allowBackup="false"` and full `data_extraction_rules.xml` exclusions apply across all files.
4. **Three-tier fail-closed `401` wipe contract (Wave 3 §4, §5):**
   - **Tier 1 — Confirmed revocation** (`401 device_revoked`, explicit unlink, account/scope change on re-auth, or local security wipe): wipe `keyring-subkey.bin`, `vault-identity.bin`, both Keystore aliases, `DeviceSigningKey` alias, `SessionStore`, verified tree/pin DB, and `OpenProvider` decrypted cache immediately.
   - **Tier 2 — Any other verified-origin `401`** (including generic `401`, unknown error code, a revoked phone returning after the 100-day tombstone expired, or Drive plain `401` if `device_expired` is not emitted): wipe `keyring-subkey.bin`, `vault-identity.bin`, their Keystore aliases, and the dead `kyd_` token so no cached key can decrypt anything until fresh `#kh=` re-auth; preserve any pending unsynced local upload queue until re-auth confirms the same `(issuer, org_id, user_id)` or triggers Tier 1.
   - **Tier 3 — Explicitly expired or transient error** (explicit `401 device_expired`/`session_expired` emitted *only after `KyDrive-Signature` verification*, or network/`5xx` errors — server must return `5xx`, never `401`, on DB/internal errors): preserve cached keys and prompt re-auth; a different account on re-auth triggers Tier 1 immediately.

### 2.2 Desktop (`kydrive-desktop`) — Proposed Key Acquisition (**Decision 1**)

`KyIdentity-server`'s `ValidateRedirectURI` (`internal/oauth/oauth.go:165-196`) enforces byte-for-byte exact URI matching (deliberately disallowing ephemeral loopback ports). At the same time, desktop OSes lack Android's verified App Links, and hosted Krotri users have no Drive passphrase or shown recovery key.

**Recommended (Option A): Reuse the `#kh=` keyring handoff via a registered `https://<host>/auth/desktop/callback` + server-bound loopback hop (`http://127.0.0.1:<port>/cb`).**

1. **Start:** `kydrive-desktop` binds an ephemeral loopback listener `127.0.0.1:0` (port `P`, `1024 <= P <= 65535`), generates in memory:
   - ephemeral 32-byte X-Wing seed (`keyring_pk`, via `ky-primitives/keyringhandoff`);
   - PKCE `code_verifier` / `code_challenge` (`S256`);
   - a new `hybridsig` (ML-DSA-65+Ed25519) device signing keypair (`core/api/sign.go`).
   If re-signing in over a held TLS pin, desktop runs `Client.Reach` first so an unvouched leaf aborts before opening the browser (preserving `migration_pin_test.go`). Desktop then POSTs `{kind: "desktop", loopback_port: P, device_name, platform, keyring_pk, code_challenge, code_challenge_method: "S256"}` to `POST /api/sso/kysignon/native/start` (same route, same 18-minute `sso_native_flows` table, same `SHA-256(keyring_pk)` storage, and same hierarchical IPv6 `/64`+`/56`+`/48` & IPv4 `/32`+`/24` quotas + fair eviction as Wave 3 `4a`). Server validates `1024 <= P <= 65535`, pins `redirect_uri = https://<host>/auth/desktop/callback`, stores `loopback_port = P` on the `sso_native_flows` row, and returns `{authorize_url, state}`.
2. **Validate & open browser:** Desktop parses `authorize_url` and aborts (zeroing `seed`) unless scheme is `https` (loopback `http` in dev tests only), origin matches expected KyIdentity issuer (`https://id.krotri.app` on hosted Krotri), single `keyring_pk` equals own `keyring_pk`, single `code_challenge` equals own `code_challenge` with `S256`, single `redirect_uri` equals `https://<host>/auth/desktop/callback`, single `state` equals returned `state`, and `prompt != "none"`. Desktop then opens `authorize_url` in the system browser.
3. **Explicit user tap on KyIdentity (`0b`):** `KyIdentity-server` treats `/auth/desktop/callback` with `native_callback: true` (`tap-js` button **"Continue to Krotri Drive"** + 55 s countdown fallback). This prevents a malicious background tab or local process from silently harvesting `#kh=` from an already-trusted browser without an explicit user click, and mints the 60 s OAuth `code` only at tap time.
4. **Server-bound loopback hop:** `GET https://<host>/auth/desktop/callback?code=...&state=...#kh=...` (strict CSP `default-src 'none'; script-src 'sha256-...'`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`) performs a **read-only** lookup of `state` in `sso_native_flows` (requiring `kind == "desktop"` and unexpired; does not consume the row) to obtain the server-bound `loopback_port` (never read from a query parameter). If missing/expired, it scrubs `#kh=` via `history.replaceState` and shows *"Return to Krotri Drive and try signing in again."* Otherwise it embeds the validated integer port in a `<meta name="kydrive-loopback-port" content="<P>">` tag (zero dynamic JS interpolation so the static script hash never changes). Its CSP-hashed script **first captures `const savedSearch = location.search` and `const savedHash = location.hash` into local variables**, then scrubs both from the `drive.krotri.app` history entry via `history.replaceState(null, '', '/auth/desktop/callback')`, and then top-level navigates using those saved values via `window.location.replace("http://127.0.0.1:" + port + "/cb" + savedSearch + savedHash)` (including `error=...` callbacks so cancellations/expiries unblock desktop immediately instead of waiting for the 10-minute timeout; top-level `GET` from HTTPS to `127.0.0.1` works uniformly across Chrome, Firefox, Edge, and Safari without mixed-content `fetch`/form blocks). The `drive.krotri.app` server never receives `#kh=` in any HTTP request or log.
5. **Loopback capture:** Desktop's `127.0.0.1:<P>` listener (bound strictly to IPv4 loopback `127.0.0.1:0`, never `0.0.0.0`) serves a minimal per-request nonce-CSP HTML page on `GET /cb` (`Cache-Control: no-store`) whose script **first captures `const savedSearch = location.search` and `const savedHash = location.hash` into local variables**, immediately scrubs both with `history.replaceState(null, '', '/cb')`, parses `code`, `error`, and `state` from `savedSearch`, and POSTs `{code, error, state, fragment: savedHash}` to same-origin `http://127.0.0.1:<P>/complete`. The `/complete` handler enforces `POST`, exact `Host == 127.0.0.1:<P>` (defeating DNS rebinding), exact `Origin == http://127.0.0.1:<P>` (defeating cross-origin CSRF), and constant-time `state` match (ignoring non-matching requests so a stray local probe cannot abort the flow). On match it stops the loopback server and renders *"Krotri Drive is linked. You can close this window."*
6. **Direct device mint & `#kh=` open:** Desktop POSTs `{code, state, code_verifier, keyring_pk, device_public_key, device_name, platform}` (never `#kh=`) to `POST /api/sso/kysignon/native/exchange` (establishing or verifying the TLS leaf + `identity_key` pin, identical to `core/api/api.go` `Redeem`). Server atomically consumes `sso_native_flows`, verifies PKCE + `SHA-256(keyring_pk)` + `claims.Keyring.Delivered == true` (else `403 keyring_not_delivered`), and calls `MintNativeDevice` (`platform` in `linux|macos|windows`, recording `sso_sid` and `sso_subject`). Desktop then calls device-signed `POST /api/sso/kysignon/native/keyring-binding`, verifies `binding.{issuer, client_id, redirect_uri, keyring_pk}`, builds canonical `H` via `ky-primitives/keyringhandoff.MarshalTranscript`, opens `#kh=`, and runs the crash-safe first-client (`Identity` + pre-computed `keyring_envelope` persisted before `PUT /api/vault-keys`, with already-encrypted pending `VaultRecovery` JSON in account SQLite cleared only after `POST /api/vault-recovery` returns `204`) or existing-account `GET /api/vault-recovery` unwrap flow from §2.1 step 3.
7. **OS keyring persistence, `401` handling, & Windows blob ceiling:**
   - Desktop stores `{token, hybridsig device key, TLS pin, vault Identity}` in the OS keyring (`zalando/go-keyring`, service `KyDrive`, slot `account:<SHA-256 identity tuple>`, preserving `account.go`'s atomic staging and migration-cleanup protocol) and zeroes the ephemeral X-Wing seed and `#kh=` subkey in memory once `Identity` and any pending `keyring_envelope` are stored.
   - **Desktop `401` policy:** `401 device_revoked` (`wipe=true`) runs `Engine.StartWipe()` (preserving unsynced edits in `~/KyDrive/Unsynced/`, deleting synced files, wiping `token`, device signing key, and vault `Identity` from OS keyring while keeping the pin-only `"-"` slot, and clearing local vault pins); `401 device_revoked` (`wipe=false`) wipes keyring secrets without deleting local files; explicit `401 device_expired` (after signature verification, Decision 4) pauses sync and prompts re-sign-in while preserving keyring vault `Identity`; any other verified-origin `401` fails closed by wiping stored `token`, device key, and vault `Identity` from the OS keyring (mirroring Android Tier 2) while preserving local files in `~/KyDrive` until re-sign-in confirms the same account.
   - **Windows Credential Manager size budget:** `CRED_MAX_CREDENTIAL_BLOB_SIZE` on Windows is **2,560 bytes**. Existing fields (`kyd_` ~50 B + `hybridsig` seed ~105 B + TLS pin ~160 B) take ~350 bytes; `Identity.Secrets()` (`AGE-SECRET-KEY-PQ-1…` ~160 B + 64 B `hybridsig` seeds ~88 B base64) adds ~260 bytes, for **~610 bytes total** — well under 2,560 bytes. Vault head pins, founder pins, member key pins, and any already-encrypted pending `VaultRecovery` JSON stay in the per-account SQLite DB (never in the OS credential blob) so the keyring item stays fixed-size regardless of workspace count.
8. **Self-hosted vault servers (non-keyring):** When a self-hosted server has `e2e_only` absent/false and exposes a vault workspace (`workspace.vault != ""`), desktop keeps its existing PKCE loopback `/link` (`core/link/link.go`) and prompts the user via the thin OS shell once for their Drive recovery key (`AGE-SECRET-KEY-PQ-1…`) or passphrase-create flow (showing the new recovery key once on first-client creation), storing the unlocked `Identity` in the OS keyring slot above.

**Alternatives considered (summarized in Decision 1):**
- **Option B:** Register a fixed loopback URI (`http://127.0.0.1:<fixed-port>/cb`) directly in KyIdentity. Inferior: breaks multi-user/multi-account port allocation and weakens `ValidateRedirectURI` on shared machines.
- **Option C:** Web-to-desktop SAS/QR wrap transfer (web app exports the recovery identity sealed to desktop's ephemeral X-Wing key). Fails when desktop is the user's first client and introduces a second key-transfer protocol outside `#kh=`.

---

## 3. Device Linking, Origin, and Request Signing

Both native clients are the native equivalent of `vault-browser`, without browser origin restrictions:

| Property | Web (`vault-browser`) | Desktop (`kydrive-desktop`) | Android (`KyDrive-for-Android`) |
|---|---|---|---|
| **Platform value** | `"vault-browser"` | `"linux"` \| `"macos"` \| `"windows"` | `"vault-android"` (hosted keyring); `"android"` (self-hosted legacy QR) |
| **`Origin` / `Sec-Fetch-Site`** | Mandatory app `Origin` (or `Sec-Fetch-Site: same-origin`) | **Must be omitted** | **Must be omitted** |
| **Linking mechanism (hosted)** | Cookie session + `KeyringApproveWindow` → `/api/devices/approve` → `/api/vault-browser/token` | `POST /api/sso/kysignon/native/{start,exchange}` (`kind="desktop"`) → direct `MintNativeDevice` | `POST /api/sso/kysignon/native/{start,exchange}` (`kind="android"`) → direct `MintNativeDevice` |
| **Device signing key** | Ephemeral Wasm P-256 / hybridsig | ML-DSA-65+Ed25519 (`hybridsig`) in OS keyring (`zalando/go-keyring`) | Hardware-backed TEE/StrongBox P-256 ECDSA in Android Keystore (`DeviceSigningKey.kt`) |
| **Request signing headers** | `KyDrive-Signature`, `KyDrive-Date`, `KyDrive-Nonce`, `KyDrive-Content-SHA256` (`kydrive-request-v1`) | Same (`core/api/sign.go`); `Content-Range` included in `signedHeaders` on chunk `PUT`s | Same (`core/Signing.kt`); `Content-Range` included in `signedHeaders` on chunk `PUT`s |
| **Token lifetime & logout** | Bound to browser session | 90-day `deviceIdle`, `sso_sid`/`sso_subject` revoked by `EndSSOSession`/`EndSSOSubject`, 100-day `deviceRevokedKeep` | Same (90-day `deviceIdle`, `sso_sid`/`sso_subject` revoked, 100-day `deviceRevokedKeep`) |

### Server Interface Delta (`kydrive-server`, Prerequisite `4a+`)

Most vault routes (`internal/api/vault.go:17-55`) already accept non-browser signed `kyd_` devices (`len(r.Header.Values("Origin")) == 0`), and `GET /api/drive/workspaces` + `POST /api/drive/personal-workspace` already accept native `kyd_` devices while blocking `vault-browser` (`internal/api/server.go:577`, `internal/drive/devices.go:303`). The small server changes required are:

1. **Wave 3 `4a` routes + desktop option:**
   - `POST /api/sso/kysignon/native/start`: accepts `kind` (`"android"` or `"desktop"`), `keyring_pk`, `code_challenge`, `code_challenge_method: "S256"`, plus `loopback_port` (`1024..65535`, required iff `kind == "desktop"`). Stores `SHA-256(keyring_pk)` + `loopback_port` + `redirect_uri` in `sso_native_flows` (store migration v18, 18-minute TTL, hierarchical prefix quotas & fair eviction).
   - `POST /api/sso/kysignon/native/exchange`: atomically consumes `sso_native_flows`, verifies PKCE + `SHA-256(keyring_pk)`, exchanges `code` at KyIdentity (`400 code_expired` on `invalid_grant`), requires `claims.Keyring != nil && claims.Keyring.Delivered` (else `403 keyring_not_delivered`), validates `device_public_key` via `drive.ParseDeviceKey`, and calls `MintNativeDevice` (preserving installer-admin refusal, `devicesPerUser = 20`, refusing `WithDevice(ctx)`, classified in `devices_access_test.go`) to mint `kyd_` with `sso_sid`, `sso_subject`, and `platform` (`"vault-android"` for Android; `"linux"|"macos"|"windows"` for desktop). Returns `{token, user_id, user, issuer, sub, org_id, devices_url, identity_key, ...}`.
   - `POST /api/sso/kysignon/native/keyring-binding`: `s.vaultDevice` (`KyDrive-Signature` mandatory, `Origin` absent, restricted to native keyring platforms `{"vault-android", "linux", "macos", "windows"}` holding a `drive_device_keyring_bindings` row — never `vault-browser` or legacy QR `android`), atomically deletes the binding row, persists a durable `keyring_verified = 1` capability on that exact `drive_devices` row in the same transaction, and returns the 60 s `keyringhandoff.Binding` (`Cache-Control: no-store`, 10/min per device).
   - **Hosted first-key enrollment gate (`PUT /api/vault-keys`):** Add durable `keyring_verified INTEGER NOT NULL DEFAULT 0` on `drive_devices` (default `0` for all legacy desktop/Android devices; set to `1` only when a native device claims its `/native/keyring-binding` row above, or when a `vault-browser` device links under `KeyringApproveWindow`). On hosted (`s.multi()`) deployments, `PUT /api/vault-keys` requires `keyring_verified == 1` (refusing any legacy/unverified `kyd_` device with `403 keyring_required`, verified by `go test ./internal/api -run TestHostedLegacyDeviceCannotEnrollVaultKey`), preventing a stale legacy device credential from immutably enrolling an unrecoverable key without `#kh=`. On self-hosted (`!s.multi()`), `PUT /api/vault-keys` retains legacy device access unchanged.
   - `GET /auth/android/callback` (static fail-closed fallback, `no-store`, strips `#kh=`), `GET /auth/desktop/callback` (read-only `state` lookup for server-bound `loopback_port`, strict CSP, `no-store`, strips `#kh=` and hops to `http://127.0.0.1:<port>/cb`), and `GET /.well-known/assetlinks.json` (HTTP 200 JSON from `KY_ANDROID_ASSETLINKS_JSON`, 404 when unset).
   - `EndSSOSession` / `EndSSOSubject` (`created < cutoff`): mark matching `drive_devices` `revoked_at = now, wipe = 1` and purge pending `drive_device_keyring_bindings`; raise `deviceRevokedKeep` from 30 days to **100 days** (outliving `deviceIdle = 90 d`).
   - Emit distinct `401 device_expired` on `deviceIdle` expiry **only after `KyDrive-Signature` verification** (Decision 4).
2. **Native vault config on `GET /api/vault/account`:**
   - Today `GET /api/vault/config` (`internal/api/vault.go:18`) uses `requireAuthenticated` (cookie-only because path does not start with `/api/drive/`), so native `kyd_` devices get `401`.
   - Extend `GET /api/vault/account` (`internal/api/vault.go:167`, already `s.vaultDevice`) additively to return `{"user_id", "org_id", "enabled", "witness_key", "steward": false}` with `Cache-Control: no-store`. Keep `GET /api/vault/config` unchanged for web sessions.

---

## 4. Witness Verification, Key Pinning, and the 5-Minute Head Check

The independent witness signs every checkpoint with a **`hybridsig.PublicKey`** (ML-DSA-65+Ed25519, 2,000 raw bytes, standard base64 on the wire) under domain `"kydrive-vault-checkpoint-v1"` (`internal/vault/checkpoint.go:16,120-126`).

### 4.1 Pinned Witness Key (**Decision 3**)

Unlike the web app without an extension (which has to trust `GET /api/vault/config` for `witness_key`), signed native apps pin the witness key independently of `kydrive-server`:
- **Hosted Krotri (`drive.krotri.app`, `drive.staging.krotri.app`):** Compile the witness `hybridsig.PublicKey` directly into signed desktop and Android release builds (per `docs/VAULT-INTEGRATION.md:107`). At open/connect time, clients refuse any `witness_key` returned by `GET /api/vault/account` that does not match the compiled-in pin (`ErrWitnessKeyMismatch`). A compromised KyDrive server cannot substitute a rogue witness key. Witness key rotation ships via signed app updates.
- **Self-hosted vault servers:** TOFU-pin `witness_key` returned by `GET /api/vault/account` on the first vault open, storing it in the OS keyring (desktop) or Keystore-sealed session store (Android). Any later change fails closed (`ErrWitnessKeyChanged`) until the user explicitly confirms the new key out of band.

### 4.2 Witness Transport

Clients reach the witness through KyDrive's signed-device witness relay `GET`/`POST /api/vault-witness/{log}` (`internal/api/vault_workspace.go:72`, 1 MiB, 10 s timeout, no redirects, no cookies). Because every checkpoint is verified locally against the pinned witness `hybridsig.PublicKey`, a dishonest KyDrive relay can withhold or delay checkpoints (blocking writes and opens fail-closed) but cannot forge a checkpoint. Using the relay avoids requiring a second TLS pin and works cleanly behind corporate proxies and mobile NATs. Direct HTTPS to the independent witness origin remains an optional future/Enterprise defense against withholding (Decision 3).

### 4.3 The 5-Minute Head Check (`MaxCheckpointAge`)

`vault.MaxCheckpointAge` is **`5 * time.Minute`** (`internal/vault/checkpoint.go:17`). Both clients enforce `vault.VerifyCheckpoint(pinnedWitnessKey, cp, wantHead, now)`:
- `0 <= now - cp.IssuedMS < 5 min` (rejects future timestamps `age < 0` and stale checkpoints `age >= 5 min`);
- `cp.RestoredMS >= 0`;
- `cp.Head == verifiedHistory.Head` (exact `log`, `sequence`, and `hash`);
- valid `hybridsig` signature under `"kydrive-vault-checkpoint-v1"`.

**When it runs:**
1. **On vault open:** Fetch all membership records and receipts (`GET /api/vaults/{id}/records?after=...`), fetch member public keys (`GET /api/vault-keys/{user}`) and public recovery chains (`GET /api/vault-recovery/{user}/records?key=<fp>` whenever a record pins an earlier fingerprint than the member's current key), verify full history (`verifyHistory`), forward any unseen receipts in batches of 32 (`POST /api/vault-witness/{log}`), fetch checkpoint (`GET /api/vault-witness/{log}`), verify checkpoint against the pinned witness key and `< 5 min` window, then unwrap the vault generation key (`openVault`).
2. **Before every write and on every sync poll (`fresh()`):** Fetch current checkpoint (`GET /api/vault-witness/{log}`). If `cp.Head` differs from the open head (another manager changed membership or rotated keys), reopen the vault from records, advance the head pin, and reload the tree before proceeding. Pass the verified fresh checkpoint in `KyDrive-Vault-Checkpoint` on every single-request version upload, resumable upload start, resumable upload complete, and signed tree op (`POST /api/vaults/{id}/items/{item}`).
3. **Clock-skew behaviour:** If `cp.IssuedMS > now` or `age >= 5 min`, fail closed and surface a clear clock-synchronization / witness-freshness error. Never relax the 5-minute window or fall back to an unverified head.

### 4.4 Device Head Pins, Key Pins, Witness Rollback, and Blocking Feed-Head Rollback Gate

Both clients implement the full membership rollback defense in [2026-12-06-vault-witness-rollback.md](2026-12-06-vault-witness-rollback.md), and **hosted production rollout of native vault clients is unconditionally blocked until complete feed-head (tree statements AND file revisions) rollback protection is built end-to-end**:
- **Durable membership head pin per `(account, vault)`:** After every verified open, persist `Head{log, sequence, hash}` atomically and pass it as `HistoryInput.Pin` on every subsequent open (`FirstOpen: true` only when no pin has ever been recorded for that vault). Refuse any shorter or forked membership log regardless of what the witness signs.
- **Fail closed on damaged pins:** If stored pin state fails JSON/schema validation, refuse to open any vault (`damaged`) — never treat corrupt pin storage as empty (matching `web/src/vault/client.ts:219-235`).
- **Founder & member TOFU pins:** Pin `(vault -> founder {user, fingerprint})` and `(user -> fingerprint)` on first verified open. A member key change accepted by a verified `rekey` + public recovery chain updates the pin cleanly; an unexplained change raises `PinChanged` and blocks writes/opens until confirmed out of band.
- **Capsule / witness restore (`409 vault.ErrRestored`):** Switch the affected vault to read-only and surface a clear restore notice. Desktop managers can trigger `Session.Replay` / `Session.ConfirmReplay` (matching `VAULT-INTEGRATION.md:132-191`); Android shows read-only and instructs a manager to confirm replay from desktop or web.
- **Unconditional blocking production-rollout gate — complete feed-head rollback protection (`VAULT-INTEGRATION.md:76-85`, [2026-12-06-vault-witness-rollback.md](2026-12-06-vault-witness-rollback.md)):** Within a single membership generation, `VerifyFeed` alone verifies signatures on whichever prefix the server returns — and modifying an existing file commits a new revision manifest *without* posting a tree statement (`TreeHead` does not advance on revision-only updates). A dishonest or restored server could therefore serve an older valid tree prefix OR roll a file back from revision `N` to `N-1` while keeping the same `TreeHead`, causing native sync clients to silently accept stale files and overwrite newer work. Hosted production rollout of native vault clients is **unconditionally blocked** (not waivable as a launch residual) until all three parts land end-to-end across `kydrive-server`, `pkg/vaultclient`, desktop, and Android:
  1. **Witnessed per-vault complete feed log (every tree statement AND every revision manifest):** KyDrive maintains a hash-chained `FeedHead` (`{log, sequence, hash}`) that advances atomically on **every** committed feed entry in `GET /api/vaults/{id}/feed` — both signed tree statements (`create`/`move`/`trash`/`restore`/`purge`) and signed file revision commits (single-request `PUT .../versions/{rev}` and resumable `POST .../complete`). KyDrive signs a publisher receipt for every committed feed entry on the vault's feed log; clients forward unseen feed receipts to `POST /api/vault-witness/{feed_log}` and verify a fresh `< 5 min` feed checkpoint (`GET /api/vault-witness/{feed_log}`) against the pinned witness `hybridsig.PublicKey` before trusting a feed or committing a write.
  2. **Durable per-vault `FeedHead` pin (covering tree statements and revisions):** After every verified feed sync, both desktop (`vault_pins` `kind='feed_head'` in account SQLite) and Android (`noBackupFilesDir/vault-state.db`) persist the verified `FeedHead` (`{log, sequence, hash}`) in account-and-vault-scoped pin storage (retained across lost access and workspace deselection, §6.1) and pass it into `pkg/vaultclient` (`FeedInput.Pin`; `FirstOpen: true` only when no pin has ever been recorded for that vault). Any shorter or forked feed prefix below the pinned `FeedHead` — whether dropping a tree statement (`go test ./pkg/vaultclient -run TestTreeHeadRollbackRefused`) or rolling back a revision-only file update (`go test ./pkg/vaultclient -run TestRevisionOnlyRollbackRefused`) — **fails closed without replacing or deleting any local files**.
  3. **Explicit complete-feed replay and manager confirmation after capsule restore:** A capsule restore marks the vault feed restored alongside the membership log; devices replay verified feed entries (both tree statements and revision manifests) they hold past the restored `FeedHead`, and unrecoverable post-snapshot loss requires explicit manager `FeedHead` confirmation (mirroring `Session.Replay` / `Session.ConfirmReplay`), so an honest capsule restore never silently rolls back files or revisions and never permanently deadlocks pinned clients.

---

## 5. Self-Hosted vs Hosted Mode

| Server / Workspace Mode | Detection Rule | Auth & Key Source | File Routes Used |
|---|---|---|---|
| **Hosted Krotri** (`drive.krotri.app`, `drive.staging.krotri.app`) | **Compiled-in pin ON** (`e2e_only = true`, keyring ON); cannot be downgraded by `/api/settings`. | `#kh=` suite keyring handoff (§2.1 Android, §2.2 Desktop). | **Vault routes only.** Never calls plaintext `/api/drive/*` content routes. |
| **Other hosted multi-tenant origin** | `GET /api/settings` (public, pre-sign-in) advertises `e2e_only: true` (or any `403 {"code":"e2e_only"}`). Classification is **monotonic per origin** once observed. | `#kh=` suite keyring handoff (if `keyring_issuer` configured). | **Vault routes only.** |
| **Self-hosted with opt-in vault workspace** | `e2e_only` absent/false, AND `GET /api/drive/workspaces` returns `workspace.vault != ""`. **Monotonic per-workspace pin:** once a non-empty `workspace.vault` ID is observed for `(account, workspace_id)`, persist that `(workspace_id -> vault_id)` pin durably. | Existing PKCE `/link` (desktop) or QR `kydrive://link` (Android) + self-hosted Drive recovery key / passphrase + TOFU witness pin. | **Vault routes** for that workspace only. **Downgrade refusal:** if the server later returns `workspace.vault == ""` or a different vault ID for a pinned workspace, **fail closed** (`ErrVaultDowngradeRefused`) and never select plaintext routes or upload local files unless the user explicitly resets that workspace's security state (`go test ./core/engine -run TestVaultWorkspaceCannotDowngradeToPlaintext`). |
| **Self-hosted non-vault workspace** | `e2e_only` absent/false, `workspace.vault == ""`, **and** no persisted vault-ID pin exists for `(account, workspace_id)`. | Existing PKCE `/link` (desktop) or QR `kydrive://link` (Android). | **Legacy plaintext `/api/drive/*` routes, byte-identical.** Existing single-tenant golden tests stay unchanged. |
| **Store-reviewer demo** (`*.demo.krotri.app`, Android offline `DemoMode`) | Explicitly excluded from compiled-in hosted pin list; single-tenant demo server does not set `e2e_only`. | Existing `KR-` review pairing / offline demo (Wave 3 §8.3). | Unchanged. |

On a hosted (`e2e_only`) drive, if `GET /api/vault/account` reports `enabled: false` (server vault/witness disabled), clients fail closed with *"Encrypted files are unavailable right now"* and never call plaintext routes. When `enabled: true` and a workspace returned by `GET /api/drive/workspaces` (including a newly created personal workspace from `POST /api/drive/personal-workspace`) has `vault == ""`:
- If the caller's workspace role is `"manager"`, the client creates a vault (`createVault`), commits genesis + forwards receipt, and binds it via `PUT /api/vaults/{id}/workspace` (matching `web/src/vault/client.ts:293-303`).
- If the caller is not a manager, the client does **not** fall back to plaintext; it displays *"Waiting for a workspace manager to initialize encryption."*

---

## 6. Sync Semantics, Vault Records, and Conflicts

### 6.1 Desktop Sync Engine (`kydrive-desktop`)

#### Architecture and `WorkspaceBackend` Split

`core/engine/engine.go` splits per-workspace sync behind a `WorkspaceBackend` interface (extending `api.Workspace` with `Vault string` for the `"vault"` field already returned by `GET /api/drive/workspaces`):
- `plaintextBackend`: wraps existing `core/api/api.go` routes untouched (single-tenant golden behaviour preserved byte-for-byte).
- `vaultBackend`: wraps `pkg/vaultclient.Session`, `pkg/vaultclient.Tree`, and signed `api.Client` requests (Decision 5 covers how `kydrive-desktop/core/go.mod` imports `pkg/vaultclient`, preserving `godebug fips140=on`).

#### Local State Additions (`core/engine/db.go`)

Additive SQLite tables/columns per account DB:
- `workspaces.vault_id TEXT NOT NULL DEFAULT ''`, `vault_feed_cursor INTEGER NOT NULL DEFAULT 0`.
- `vault_pins(kind TEXT NOT NULL, id TEXT NOT NULL, value_json TEXT NOT NULL, PRIMARY KEY(kind, id))` — durable account-and-vault-scoped tombstone pin storage **retained across lost access and workspace deselection** (cleared only on explicit user security-state reset or full Tier 1 account wipe):
  - `kind='workspace_vault'` (`id = workspace_id`): monotonic workspace-to-vault-ID pin (prevents a restored/dishonest self-hosted server from downgrading a vaulted workspace back to plaintext);
  - `kind='vault_head'` (`id = vault_id`): newest verified membership `Head{log, sequence, hash}`;
  - `kind='feed_head'` (`id = vault_id`): newest verified complete `FeedHead{log, sequence, hash}`;
  - `kind='vault'` (`id = vault_id`): founder pin `{user, fingerprint}`;
  - `kind='key'` (`id = user_id`): member public-key fingerprint pin;
  - `kind='verified'` (`id = user_id`): user-verified safety number fingerprint.
- `vault_remote(workspace TEXT NOT NULL, id TEXT NOT NULL, kind TEXT NOT NULL, parent TEXT NOT NULL, name TEXT NOT NULL, state TEXT NOT NULL, latest INTEGER NOT NULL, manifest_json TEXT NOT NULL, PRIMARY KEY(workspace, id))` holding the verified remote `Tree` state independently of what has finished downloading to disk (so an interrupted download retries cleanly on the next pass).
- `items.local_digest TEXT NOT NULL DEFAULT ''` and `items.vault_manifest_json TEXT NOT NULL DEFAULT ''` recording the last revision actually placed on disk.

**Plaintext digest invariant (critical difference from plaintext sync):** No vault route carries a plaintext digest, plaintext size, or client mtime (`VAULT-INTEGRATION.md:443`); `vault.Revision` commits only to ciphertext size and ciphertext SHA-256. Desktop therefore computes and stores **`local_digest` (plaintext SHA-256)** alongside `(local_size, local_mtime, local_inode, local_ctime)` whenever it decrypts a downloaded version or finishes sealing/uploading a local file. Local change detection (`changed()`) compares on-disk stat fields and plaintext `local_digest` — never the manifest's ciphertext digest or size.

#### Pull Pass (Feed Verification & Downloads)

1. Run `fresh()` (5-minute witness check). If `cp.Head` advanced, re-verify membership records + recovery chains, update `vault_pins` (`kind='vault_head'`), and reset/reload the verified tree from cursor `0`.
2. If the user is a `"manager"` of a shared vault workspace, run workspace-member reconciliation (`GET /api/vaults/{id}/workspace-members`, matching `client.ts:407-432`) to add enrolled members, update roles, and remove (rotating the key) revoked members; refuse unverified member key changes (`PinChanged`).
3. Page `GET /api/vaults/{id}/feed?after=<cursor>` into `Tree.VerifyFeed`, checking every signature, complete `FeedHead` chain (covering every tree statement and file revision manifest), persisted `vault_pins` `kind='feed_head'` pin (refusing any shorter or forked feed prefix or rolled-back file revision fail-closed without touching local files, §4.4), witnessed feed checkpoint, and contiguous file revision numbers, and persist the verified remote state (`vault_remote`, `vault_pins` `kind='feed_head'`, and `vault_feed_cursor`) atomically in SQLite without marking `items` synced until each file is placed on disk.
4. For each added/updated file in `vault_remote` ahead of `items`, download `GET /api/vaults/{id}/files/{file}/versions/{latest}` (verifying `KyDrive-Vault-Revision` equals the verified tree manifest) and stream through `Session.BeginOpen` → `Write` → `End` into a hidden temp file (`0600`) inside the workspace directory while computing plaintext SHA-256 (`remote_digest`). **Only after `End` confirms the entire ciphertext SHA-256 and size match the signed manifest** does desktop place the file, and it **never overwrites an unsynced local edit**:
   - Before starting the download, sample the existing destination's `(size, mtime, inode, ctime)` and check `changed()` (falling back to plaintext SHA-256 against `items.local_digest`).
   - Immediately before placing the verified temp file at `~/KyDrive/<workspace>/<path>`, re-stat the destination to catch edits made while the download was in flight.
   - If the destination differs from the last-synced `items` row (or is an untracked local file at the target path): compare its plaintext SHA-256 against `remote_digest`. If identical, adopt the remote revision without duplicating; if different, move the local copy to a conflict copy (`engine.conflict()`, `<stem> (conflict <device> <date>)<ext>`) before atomically renaming the verified temp file into place (leaving the conflict copy for the push pass to upload as a new file ID, or surfacing it via `readerEdits()` in a reader workspace).
   - Similarly, on a remote `trash` or `move` affecting a tracked file with unsynced local edits (`changed()` true), preserve the local edit (conflict copy / `~/KyDrive/Unsynced/`) instead of deleting or overwriting it.
   - **Remote folder removal / `trash` (descendant preservation):** Before removing any local folder due to a remote folder `trash`, recursively walk the local folder subtree and classify **every** descendant (both tracked files and **untracked** local files and subdirectories) against `items` (`changed()` + `local_digest`). Move every modified or untracked descendant into a conflict copy or `~/KyDrive/Unsynced/` (preserving its relative path, matching `engine.evict()`), and remove the folder and commit the remote removal in `items` **only after preservation of every descendant succeeds** (`go test ./core/engine -run TestVaultRemoteFolderTrashPreservesUnsyncedDescendants`).
   - Only after placement succeeds does desktop update `items` with the new revision, `vault_manifest_json`, `local_digest`, and stat metadata. Failed/aborted streams delete the temp file immediately without touching the destination.
5. Untrusted decrypted names continue through `engine.go`'s existing path-traversal, Windows reserved-name, macOS normalization, and symlink/junction defenses (`FuzzServerNames`).

#### Push Pass (Sealing, Uploads, Tree Ops, and Conflicts)

1. **New file:** Generate UUID `fileID`, run `fresh()`, stream plaintext through `Session.BeginSeal(fileID, 1)` into a `0600` temp ciphertext file in `$TMPDIR`/app cache (bounded RAM; deleted in `finally`), computing plaintext `local_digest` during the same read pass.
   - If ciphertext `<= 32 MiB`: upload via `PUT /api/vaults/{id}/files/{fileID}/versions/1` with `KyDrive-Vault-Revision` and `KyDrive-Vault-Checkpoint`.
   - If ciphertext `> 32 MiB` (up to server's `KYDRIVE_MAX_FILE_SIZE`): `POST /api/vaults/{id}/files/{fileID}/uploads` → 8 MiB chunks via `PUT /api/vault-uploads/{sid}` with signed `Content-Range` (resuming from `Upload-Offset` / `GET /api/vault-uploads/{sid}` on retry) → `POST /api/vault-uploads/{sid}/complete` with a fresh `< 5 min` `KyDrive-Vault-Checkpoint`.
   - Commit placement via `POST /api/vaults/{id}/items/{fileID}` (`Action: create`, `Kind: file`, `Parent`, sealed `Name` + keyed `Tag`, fresh checkpoint).
2. **Modified existing file:** Same sealing & upload flow as `Number = item.Revision + 1` (no `create` op needed).
3. **Rename / Move / New Folder:** Post signed `Action: create` (`Kind: folder`) or `Action: move` (`Parent`, sealed `Name`, keyed `Tag`) to `POST /api/vaults/{id}/items/{id}`. **Cross-workspace move:** different vaults have different keys, so seal + upload + `create` into the destination vault first, verify commit, and only then `trash` in the source vault (never delete source before destination commits).
4. **Trash & Large-Delete Guard:** Local deletes post `Action: trash` (files and folders). Desktop **never** auto-purges vault items. The existing `Deletes` / `ConfirmDeletes` large-delete guard applies identically.
5. **Conflict & `409` Handling (Invariant: user work is never deleted):**
   - **`409` stale membership head / generation** (on upload start/complete or tree op): reopen vault (`open()`), verify new head & checkpoint, reload feed, re-seal under the new generation key (up to 2 retries).
   - **`409` concurrent file revision** (`latest + 1` already committed by another device): pull latest feed, decrypt remote `latest + 1` to temp file and compare plaintext SHA-256. If identical to local file, adopt remote revision; if different, move local modified copy to conflict copy (`<stem> (conflict <device> <date>)<ext>`, reusing `engine.conflict()`), upload conflict copy as a new file ID, and move remote `latest + 1` into the original path.
   - **`409` stale `TreeHead` on `create`/`move`/`trash`:** pull latest feed; if a live sibling already holds the same `(parent, tag)` name, rename the local file/folder to a conflict copy before retrying; otherwise rebuild and re-sign the op against the new `TreeHead` (up to 3 retries).
   - **Reader workspaces:** `readerEdits()` stays unchanged (never signs or uploads; surfaces local edits as issues).
   - **Lost access or workspace unchosen (workspace-local):** Run `engine.lose(w)` — move that workspace's unsynced local edits to `~/KyDrive/Unsynced/`, delete that workspace's synced files, and drop that workspace's `workspaces`, `items`, and `vault_remote` rows, while **retaining** all account-and-vault-scoped rollback pins in `vault_pins` (`workspace_vault`, `vault_head`, `feed_head`, founder `vault`, and member `key` pins) as durable tombstones alongside the account's OS keyring credential, vault `Identity`, and other chosen workspaces. If the same vault later reappears (re-selected or after a server/witness rollback), the client always reapplies those retained pins and never treats the vault as `FirstOpen` (cleared only through an explicit user security-state reset; verified by `go test ./core/engine -run TestVaultLostAccessRetainsRollbackPins`).
   - **Account-wide `401 device_revoked (wipe=true)` or unlink:** Run `Engine.StartWipe()` — move unsynced local edits across all workspaces to `~/KyDrive/Unsynced/`, delete synced files, wipe `token`, device signing key, and vault `Identity` from the OS keyring (keeping only the pin-only `"-"` TLS slot), and clear all local vault pins and SQLite state.
   - **Rate budget:** Server permits 1,200 vault req/min per device (`defaultVaultBudget.Device`); desktop paces large initial syncs and respects `429 Retry-After`.
6. **Thin OS shell RPC additions (`core/cmd/kydrive-sync/rpc.go`):** Add non-secret status fields (`VaultMode`, `VaultError`, `PinPrompt`) and narrow RPC methods (`ConfirmPinChange`, `UnlockSelfHostedVault`) so Linux/macOS/Windows shells render vault states without gaining any crypto or HTTPS code.

### 6.2 Android Client (`KyDrive-for-Android`) — Hand-off Contract for `sea-lavender` (Usagi)

Android builds run on Usagi (`sea-lavender`, one Neon app at a time) after desktop lands. This section is the complete contract for that build.

#### Crypto Core Choice (**Decision 2**)

Wave 3 `#kh=` uses BouncyCastle 1.87 in Kotlin (`KyIdentity-server#422` §3.1). For the **Vault protocol** (`filippo.io/age` ML-KEM-768+X25519 hybrid recipient & STREAM encryption + `ky-primitives/hybridsig` ML-DSA-65+Ed25519 + record/recovery/tree/feed/replay verification):
- **Recommended (Option A, reaffirms 28 Nov D4B):** Package a thin Go wrapper (`pkg/vaultmobile` over `pkg/vaultclient`) as an Android `.aar` via **`gomobile bind`** (pinned reproducible build). **Strict boundary:** Go performs **only** in-memory/streaming crypto and protocol verification (`Identity`, `Session`, `Tree`, `SealStream`, `OpenStream`, `VerifyCheckpoint`, `VerifyRecoveryChain`, `SafetyNumber`). Go does **zero** HTTP, **zero** TLS, and **zero** Keystore/file-policy I/O. Kotlin keeps `Api.kt` (`CertFloor` + `TlsPin`), P-256 `DeviceSigningKey`, `SessionStore`, `#kh=` X-Wing HPKE, Keystore wrapping, `OpenProvider`, and UI.
- **Alternative (Option B):** Pure Kotlin implementation over BouncyCastle 1.87. Avoids Go runtime in the APK (~6–8 MB compressed estimate, unverified on device) but duplicates ~2,500 LOC of security-critical crypto and state-machine verification.

#### Android Vault Operations (`VaultDrive : DriveBackend`)

1. **Workspace list & browsing:**
   - Extend `Workspace` in `core/Drive.kt` with `val vault: String = ""` for the `"vault"` field returned by `GET /api/drive/workspaces` (and `POST /api/drive/personal-workspace` on first open if missing).
   - Open the selected workspace's bound vault (running §4's full history verification, head-pin check, recovery-chain check, receipt forwarding, and 5-minute witness check). If `workspace.vault == ""` on hosted and role is `"manager"`, create & bind the vault; otherwise show waiting state.
   - Page `GET /api/vaults/{id}/feed?after=<cursor>` through `Tree.VerifyFeed`, verifying the persisted `FeedHead` pin (refusing any shorter or forked prefix or revision-only rollback fail-closed, §4.4) and witnessed complete-feed checkpoint. Persist per-vault pins (monotonic `workspace_vault` pin, membership `Head`, complete `FeedHead`, founder pin, member key pins) in account-and-vault-scoped tombstone tables inside private SQLite `noBackupFilesDir/vault-state.db` (retained if a workspace disappears so reappearing vaults never revert to `FirstOpen`; cleared only on explicit user security-state reset, account change, or Tier 1 wipe; excluded from backups; zero file plaintext bytes stored). Render folders, files, and Trash from the verified `Tree`.
2. **Uploads (file picker & share-sheet `ACTION_SEND` / `ACTION_SEND_MULTIPLE`):**
   - Replace plaintext `Drive.upload` with streaming vault seal: read from `ContentResolver` `InputStream` → `SealStream` → `0600` temp ciphertext file in `app.cacheDir` (always deleted in `finally`, also swept in `SessionStore.wipe()`).
   - Upload via `PUT /api/vaults/{id}/files/{fileID}/versions/1` (`<= 32 MiB` ciphertext) or resumable `POST /api/vaults/{id}/files/{fileID}/uploads` → 8 MiB `PUT /api/vault-uploads/{sid}` (with `Content-Range` signed by `DeviceSigningKey`!) → `POST .../complete` (fresh `< 5 min` checkpoint) → `POST /api/vaults/{id}/items/{fileID}` (`Action: create`, sealed `Name` + keyed `Tag`).
   - On `409` stale head/generation: reopen vault and re-seal once. On `409` duplicate live name in the target folder: append ` (2)`, ` (3)`, … (preserving extension, `ValidName`-checked) or prompt before retrying.
   - **Unlocked-device constraint (`setUnlockedDeviceRequired(true)`):** Vault keys unwrap only while the device is unlocked (`!keyguardManager.isDeviceLocked`). Active uploads run in `Work.kt` while unlocked. If the screen locks before a queued upload starts (or while waiting to unwrap the vault key), defer it instead of dropping it or failing generically: while the process is alive with deferred uploads, dynamically register a broadcast receiver for `Intent.ACTION_USER_PRESENT` (ordinary screen unlock — **not** `ACTION_USER_UNLOCKED`, which fires only once after boot) that checks `!keyguardManager.isDeviceLocked`, resumes the deferred queue, and unregisters once drained; also recheck `!keyguardManager.isDeviceLocked` on `MainActivity.onResume()` and via bounded retry backoff if the receiver did not fire (tested by locking and unlocking the screen while Drive stays in the background).
3. **Open / Preview (`OpenProvider.kt`) & Save to device (`saveAs`):**
   - **No unverified streaming ranges:** Plaintext `OpenProvider.kt:48-68` uses `RangeReader` over HTTP byte ranges. In vault mode, `age` STREAM chunks sit behind an age header and are authenticated end-to-end by the signed `Revision` manifest's whole-ciphertext SHA-256 (`VAULT-INTEGRATION.md:445-447`, `web/src/vault/client.ts:541-560`). Android **must never** hand unverified mid-stream plaintext to an external viewer.
   - Instead, download `GET /api/vaults/{id}/files/{file}/versions/{latest}` (verifying `KyDrive-Vault-Revision` matches the verified tree manifest), stream through `OpenStream` into `noBackupFilesDir/open-cache/<uuid>.tmp`, verify `openEnd` (full ciphertext SHA-256 + size == manifest), atomically rename to `noBackupFilesDir/open-cache/<uuid>`, and serve read-only via `OpenProvider` using `ProxyFileDescriptorCallback` guarded on every read by the existing `generation` + `Lock.app.isLocked()` kill-switch (so an App Lock or wipe mid-read stops returning further bytes immediately). Delete `noBackupFilesDir/open-cache/` immediately on `OpenProvider.forget()` (triggered by App Lock, background lock timeout, unlink, or Tier 1 wipe), in `SessionStore.wipe()`, and unconditionally on cold start in `KyDriveApp.onCreate()` (alongside sweeping any interrupted upload ciphertext temp files in `cacheDir`).
   - For `"Save to device"` (`saveAs`), run the identical verified decrypt to temp file first, then copy verified plaintext to the user-selected SAF `Uri` and delete the temp file in `finally`.
4. **Offline copies:**
   - `KyDrive-for-Android@4149cf1` ships no offline-sync folder today. Any future offline-pinned file feature must store ciphertext-at-rest (or Keystore-wrapped blobs under `setUnlockedDeviceRequired(true)`) in `noBackupFilesDir` alongside its verified `Revision` manifest and vault `Head` pin, decrypting only while unlocked and purging completely on Tier 1 revocation.
5. **Hosted (`e2e_only`) UI gating (matching `2026-12-04-workspace-vaults.md`):**
   - Hide New Document / Whiteboard (`POST /api/drive/workspaces/{id}/documents`), Guest Links, and `/g/` link handling.
   - Show Shared-with-me list without open/download actions until E2E item shares exist.
   - Surface the server's `e2e_only` error text if any legacy route answers `403 e2e_only`.
   - **Out of scope:** Photo backup (follow-up only).

---

## 7. Migration for Existing Installs

No hosted Krotri production users exist yet, staging is wiped before rollout, and owner decision D14 mandates **start empty** (no plaintext-to-vault server migration):

- **Self-hosted non-vault installs (desktop & Android):** Zero migration; plaintext sync and browsing stay byte-identical.
- **Desktop — existing install meeting a hosted (`e2e_only`) or newly-vaulted server:**
  - Never delete or overwrite local user files.
  - If an existing link lacks a vault key on a hosted origin, pause sync, mark the account *"Sign in again to enable encrypted sync"*, and run the §2.2 `#kh=` link into the same `account:<id>` slot.
  - If a previously plaintext local workspace folder holds files when its server workspace becomes a vault (or is bound to an empty vault), move unmatched local files to `~/KyDrive/Unsynced/` (never auto-delete, never silently adopt).
  - For a self-hosted opt-in vault workspace, prompt once for the Drive recovery key / passphrase.
- **Android — existing install on hosted (`e2e_only`):**
  - `KyDrive-for-Android@4149cf1` holds no pre-keyring vault keys and no local unsynced document store (Wave 3 §7).
  - An existing hosted `platform = "android"` session lacks a `vault-android` keyring binding and vault key: on launch against a hosted (`e2e_only`) origin, show a one-tap *"Sign in with Krotri Account"* prompt (`#kh=` flow, revoking the old `kyd_` device via `DELETE /api/devices/self` once the new `vault-android` device is active).

---

## 8. Cross-Client Crypto Vectors, CI Interop, and Build Order

### 8.1 Shared Frozen Vectors

Reuse the exact crypto implementation that powers the web client (`pkg/vaultclient` compiled to Wasm) plus Wave 3 `0a` (`ky-primitives/keyringhandoff/testdata/vectors.json`):

1. Add a frozen cross-client fixture `pkg/vaultclient/testdata/vault-interop-v1.json` in `kydrive-server`, exercised in `go test ./pkg/vaultclient` (native Go AND `GOOS=js GOARCH=wasm` web build), `kydrive-desktop` CI, and `KyDrive-for-Android` JUnit CI:
   - Account key fingerprint (`SHA-256` of canonical `{recipient, signing}` JSON);
   - Signed genesis & membership records (`kydrive-vault-member-v1`, including `add`, `role`, `remove`, `rekey`);
   - Signed recovery chain (`register`, `rotate`, `replace`) and `keyring/1` `purpose = "recovery"` envelope (`app = "kydrive"`, `AGE-SECRET-KEY-PQ-1…`);
   - Witness checkpoint (`kydrive-vault-checkpoint-v1`, both `restored_ms == 0` and non-zero `restored_ms`);
   - Encrypted file/folder name seal/open (`kydrive-vault-name-key-v1`, `kydrive-vault-name-v1`) and parent-bound keyed tag (`kydrive-vault-name-tag-v1`);
   - Signed tree statements (`kydrive-vault-deletion-v1`: `create`, `move`, `trash`, `restore`, `purge`);
   - `age` hybrid file revision ciphertext + signed manifest (`kydrive-vault-file-revision-v1`), plus negative cases (tampered ciphertext byte, wrong revision number, stale checkpoint `>= 5 min`, rolled-back head below pin).

### 8.2 Real-Server CI Interop Test

Extend `kydrive-desktop`'s existing `real-server` CI job (which already builds a pinned `kydrive-server` binary) to also build and run `cmd/vault-witness` plus a local fake OIDC/KyIdentity test double:

1. **Web → Desktop:** `pkg/vaultclient` (reference web client) enrolls key, registers `keyring_envelope`, creates and binds a workspace vault, and uploads an encrypted file → `kydrive-desktop` links via §2.2 `#kh=` loopback handoff, unwraps `keyring_envelope`, verifies witness checkpoint against its pinned witness key, syncs the file to disk, and asserts exact plaintext bytes.
2. **Desktop → Web + Conflict:** `kydrive-desktop` modifies the file, creates a folder, and races against a concurrent `pkg/vaultclient` edit to the same file → assert conflict copy created and uploaded (zero local edits lost), and `pkg/vaultclient` verifies the feed, signatures, and decrypts both revisions byte-for-byte.
3. **Witness & Pin Enforcement:** Advance witness clock past `5 min` (upload/open refused fail-closed); serve a shorter/forked membership history below desktop's stored head pin (refused fail-closed); serve an earlier valid tree prefix (`go test ./pkg/vaultclient -run TestTreeHeadRollbackRefused`) or roll a modified file back from revision `N` to `N-1` within the same `TreeHead` (`go test ./pkg/vaultclient -run TestRevisionOnlyRollbackRefused`, plus desktop real-server sync test — assert sync fails closed without replacing or deleting local files); return `workspace.vault == ""` for a previously vaulted self-hosted workspace (`go test ./core/engine -run TestVaultWorkspaceCannotDowngradeToPlaintext` — refused fail-closed without touching plaintext routes); serve mismatched witness key on hosted pin (refused fail-closed).
4. **Back-channel Logout & Revocation:** Trigger `EndSSOSession` → desktop receives `401 device_revoked` (`wipe=true`), moves unsynced local edits to `~/KyDrive/Unsynced/`, removes synced files, and wipes OS keyring secrets and vault pins.

Mirror tests 1–4 for Android in `KyDrive-for-Android` (JVM integration test against real `kydrive-server` + `vault-witness` where feasible, plus staging Moto/emulator E2E on Usagi verifying Custom Tabs + App Link + `OpenProvider` full-ciphertext verification + Tier 1/2/3 `401` wipes).

### 8.3 Build Order

1. **Server prep (`KyIdentity-server` `0b` + `kydrive-server` `4a+` + mandatory feed-rollback gate):** Register `/auth/desktop/callback` as `native_callback: true` in `0b`; land `kydrive-server` Wave 3 `4a` + desktop `loopback_port`/`/auth/desktop/callback` + `drive_devices.keyring_verified` hosted first-key enrollment gate (`TestHostedLegacyDeviceCannotEnrollVaultKey`) + `GET /api/vault/account` witness config + frozen `vault-interop-v1.json`; land complete per-vault feed witnessing (tree statements AND revision manifests), durable `FeedHead` pinning (`TestTreeHeadRollbackRefused`, `TestRevisionOnlyRollbackRefused`), and capsule-restore complete-feed replay/confirmation (§4.4, unconditionally blocking hosted production rollout).
2. **Desktop PR (`kydrive-desktop`, Major, `sea-campion`):** `#kh=` hosted linking, OS keyring vault identity, `pkg/vaultclient` sync backend, monotonic per-workspace vault-ID pinning (`TestVaultWorkspaceCannotDowngradeToPlaintext`), witness pin + 5-min head check + `FeedHead` pin enforcement, real-server CI interop test.
3. **Android PR (`KyDrive-for-Android`, Usagi, `sea-lavender`):** Wave 3 `4b` keyring hooks + `VaultDrive` (Decision 2 engine) + monotonic per-workspace vault-ID pinning + `FeedHead` pin enforcement + verified `OpenProvider` + Moto/emulator tests.

---

## Trust boundary

*Agent-written trust boundary (Gemini 4 Neon); no human has reviewed this spec.*

**What the clients trust:**
- **Signed app binaries and compiled-in hosted pins:** `kydrive-desktop` and `KyDrive-for-Android` trust their own signed release binaries for compiled-in hosted origins (`drive.krotri.app`, `drive.staging.krotri.app`) and their compiled-in witness `hybridsig.PublicKey` pin.
- **OS secret storage & local user boundary:** Desktop trusts the OS keyring (`zalando/go-keyring`) and the local OS user account (any process running as the same desktop user can read `~/KyDrive` plaintext and the keyring). Android trusts Android Keystore (StrongBox/TEE) with `setUnlockedDeviceRequired(true)` and OS App Link `DOMAIN_STATE_VERIFIED` enforcement against `assetlinks.json`.
- **`id.krotri.app` inside the browser (pre-KyVerify):** Same boundary as Wave 2 and Wave 3 (`KyIdentity-server#422` §9.1): `id.krotri.app` JS unwraps the SRK and seals `#kh=`; mitigated by CSP, SRI, `Integrity-Policy`, and KyIdentity's `tap-js` confirmation.
- **TLS pinning:** Both clients trust TOFU TLS leaf pins + signed rollover keys (`identity_key`), preventing unvouched MITM leaves from receiving device credentials or `#kh=` exchanges.

**What the clients must never allow:**
1. **Plaintext leakage on hosted drives:** Never send a plaintext file byte, plaintext filename, vault private key, `AGE-SECRET-KEY-PQ-1…`, `#kh=`, or X-Wing seed to `kydrive-server`, and never call legacy plaintext `/api/drive/*` content routes when `e2e_only` is pinned or observed.
2. **Downgrade of hosted origins or vaulted workspaces:** Never allow an unauthenticated `GET /api/settings` response to downgrade a compiled-in hosted origin out of keyring or `e2e_only` mode, never fall back to a per-app passphrase on hosted Krotri, and never allow a missing or changed `workspace.vault` ID on any server (including self-hosted) to downgrade a previously pinned vaulted workspace to plaintext routes.
3. **Unverified ciphertext release:** Never move a downloaded file into `~/KyDrive` (desktop) or expose plaintext via `OpenProvider` / SAF export (Android) before the entire ciphertext's size and SHA-256 match the signed `Revision` manifest from the verified `Tree`.
4. **Forged, stale, or rolled-back vault or feed heads:** Never accept a witness checkpoint signed by an unpinned key, older than `5 minutes` (`age >= MaxCheckpointAge` or `age < 0`), citing a membership history shorter than or forked from the device's persisted `Head` pin, or serving a shorter/forked feed prefix (missing tree statements OR rolled-back file revisions) below the device's persisted `FeedHead` pin (unconditionally blocking production rollout per §4.4).
5. **Silent `#kh=` theft, loopback hijacking, or legacy-device key-enrollment lockout:** Never open `authorize_url` without validating issuer, `keyring_pk`, `code_challenge`, and `redirect_uri`; never trust a query-supplied loopback port on `/auth/desktop/callback` (always server-bound on `sso_native_flows`); never auto-redirect `#kh=` on desktop without KyIdentity `tap-js` user confirmation; never accept custom URL schemes for `#kh=` on Android; never allow a hosted device without durable `keyring_verified == 1` (set only on keyring-binding claim) to call `PUT /api/vault-keys`.
6. **Stale key retention after revocation:** Never retain vault keys, keyring subkeys, or decrypted caches after `401 device_revoked` (Tier 1) or retain cached keyring subkeys/vault keys across an unexplained verified-origin `401` (Tier 2).
7. **Data loss on desktop:** Never delete unsynced local edits or untracked local descendants on concurrent conflict, pull replacement, remote folder removal/trash, workspace eviction, lost access, or `wipe=true` revocation (always preserve in conflict copies or `~/KyDrive/Unsynced/` before mutating synced folders or committing `items`).

**Tests that fail if these boundaries break (each requires a revert proof in its implementation PR):**
- `TestHostedRefusesPlaintextRoutesAndDowngrade` (desktop + Android): flipping `e2e_only: false` in a fake `/api/settings` for a pinned hosted origin still refuses plaintext routes and keeps keyring mode ON.
- `TestVaultWorkspaceCannotDowngradeToPlaintext` (`go test ./core/engine -run TestVaultWorkspaceCannotDowngradeToPlaintext`, plus Android equivalent): returning `workspace.vault == ""` or a changed vault ID for a previously vaulted self-hosted workspace fails closed without calling plaintext routes or uploading local files.
- `TestHostedLegacyDeviceCannotEnrollVaultKey` (`go test ./internal/api -run TestHostedLegacyDeviceCannotEnrollVaultKey`): a legacy non-keyring-verified `kyd_` device on hosted multi-tenant mode receives `403 keyring_required` from `PUT /api/vault-keys`, while a keyring-verified device succeeds and self-hosted legacy devices stay unaffected.
- `TestVaultDownloadRejectsTamperedCiphertext` (desktop + Android `OpenProvider`): flipping 1 byte of downloaded ciphertext fails `openEnd` and leaves zero plaintext file in `~/KyDrive` or `noBackupFilesDir/open-cache/`.
- `TestWitnessPinAndFiveMinuteWindow` (desktop + Android): wrong witness key, `age == 5m0s`, `age == -1s`, or history shorter/forked below persisted `Head` pin all fail closed.
- `TestVaultLostAccessRetainsRollbackPins` (`go test ./core/engine -run TestVaultLostAccessRetainsRollbackPins`, plus Android equivalent): after losing access to or deselecting a vaulted workspace, membership `Head`, complete `FeedHead`, founder, and `workspace_vault` pins stay retained; when the same vault returns on a rolled-back pre-revocation history or older feed, sync fails closed instead of treating it as `FirstOpen`.
- `TestTreeHeadRollbackRefused` & `TestRevisionOnlyRollbackRefused` (`go test ./pkg/vaultclient -run 'Test(TreeHead|RevisionOnly)RollbackRefused'`, plus desktop + Android sync tests): serving an earlier valid tree prefix OR rolling a modified file back from revision `N` to `N-1` within the same membership generation after a newer `FeedHead` was pinned fails closed without replacing or deleting local files.
- `TestVaultRemoteFolderTrashPreservesUnsyncedDescendants` (`go test ./core/engine -run TestVaultRemoteFolderTrashPreservesUnsyncedDescendants`): a remote folder trash over a local folder containing modified or untracked descendants moves every unsynced descendant to conflict copies / `~/KyDrive/Unsynced/` before removing the folder or committing `items`.
- `TestDesktopHandoffRejectsUntrustedLoopbackAndUrlSwap` (server + desktop): query-param port override on `/auth/desktop/callback`, swapped `keyring_pk` in `authorize_url`, or `delivered == false` on `/native/exchange` all fail closed.
- `TestRevocationWipesKeysPreservesUnsynced` (desktop + Android): `401 device_revoked` (`wipe=true`) wipes OS keyring/Keystore vault & subkey secrets and moves unsynced desktop edits to `~/KyDrive/Unsynced/`; Android Tier 2 generic `401` wipes Keystore subkey + vault identity while preserving pending upload queue.
- `TestCrossClientInteropRealServer` (desktop CI + Android staging): real `kydrive-server` + `vault-witness` round-trip with web `pkg/vaultclient`, concurrent edit conflict copy, and revocation.

---

## Decisions for the owner

1. **Desktop vault key acquisition on hosted Krotri (§2.2):**
   - **Option A (Recommended):** Reuse the `#kh=` suite keyring handoff via a registered `https://<host>/auth/desktop/callback` + KyIdentity `tap-js` confirmation + server-bound loopback hop (`http://127.0.0.1:<port>/cb`), sharing Wave 3 `4a`'s `sso_native_flows`, `MintNativeDevice`, `delivered`-only check, and `sso_sid` logout revocation. Zero Drive passphrase/recovery key prompts; works identically on Linux, macOS, and Windows; zero changes to KyIdentity's exact `ValidateRedirectURI`.
   - **Option B:** Allow direct fixed-port loopback redirect URIs (`http://127.0.0.1:<port>/cb`) in KyIdentity. (Not recommended: port collisions across accounts/users and weaker redirect binding.)
   - **Option C:** Web-to-desktop SAS/QR pairing transfer of the recovery identity. (Not recommended: fails when desktop is the user's first client and adds a second key-transfer protocol.)

2. **Android vault crypto implementation (§6.2):**
   - **Option A (Recommended, reaffirms 28 Nov D4B):** Package a thin Go wrapper (`pkg/vaultmobile` over `pkg/vaultclient`) as a reproducible `gomobile bind` `.aar` for crypto and vault state verification only, keeping all networking, TLS pinning, Keystore, `#kh=`, and UI in Kotlin. Single audited vault implementation across server, web, desktop, and Android.
   - **Option B:** Reimplement the full vault protocol (`age` hybrid ML-KEM-768+X25519 + STREAM + `hybridsig` + record/recovery/tree/feed state machine) in pure Kotlin over BouncyCastle 1.87. Smaller APK and Gradle-only build, at the cost of duplicating and maintaining ~2,500 LOC of security-critical code.

3. **Witness key pinning and transport for native clients (§4.1–§4.2):**
   - **Option A (Recommended):** Compile the hosted Krotri witness `hybridsig.PublicKey` directly into signed desktop and Android releases (TOFU-pinned for self-hosted vault servers), and reach the witness through KyDrive's signed-device relay `GET`/`POST /api/vault-witness/{log}` (relay can withhold but cannot forge checkpoints).
   - **Option B:** Also require native clients to contact the independent witness origin directly over HTTPS (adds a second TLS pin and firewall/egress surface to protect against a withholding KyDrive server).

4. **Distinct `401 device_expired` on Drive 90-day `deviceIdle` expiry (§2.1, §3):**
   - **Option A (Recommended):** Have `kydrive-server` emit `401 {"error":"device_expired"}` on 90-day `deviceIdle` expiry *only after `KyDrive-Signature` verification succeeds*, so idle devices keep their cached subkey/vault key for smooth re-auth (Tier 3) while revoked/unknown/post-100-day credentials still fail closed (Tier 1/2).
   - **Option B:** Keep generic `401` on `deviceIdle` expiry and accept Tier 2 fail-closed subkey wipe + fresh `#kh=` re-auth after 90 days idle.

5. **How `kydrive-desktop` consumes `pkg/vaultclient` (§6.1):**
   - **Option A (Recommended):** Import `github.com/Busnes-app/kydrive-server/pkg/vaultclient` directly at a pinned commit/tag in `kydrive-desktop/core/go.mod` (only `filippo.io/age`, `ky-primitives/hybridsig`, and `google/uuid` compile into the desktop binary), update `docs/DEPENDENCIES.md`, and verify `godebug fips140=on`.
   - **Option B:** Move the shared vault protocol and client packages into `ky-primitives` first so `kydrive-desktop/core/go.sum` carries zero server indirect dependencies (cleaner dependency graph, adds a prerequisite PR across `ky-primitives` and `kydrive-server`).
