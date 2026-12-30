# Vault control plane

KyDrive can store and commit signed vault membership records. A separate witness can
checkpoint those records. Linked devices can store immutable ciphertext versions and
bind a CryptPad editing session to a signed vault head.

Every record is signed for one kind of vault, for good. The server takes records of the kind
`workspace` only. Clients can read the other kind, `people`, which is not in use yet. A client says
which kind it opens (`HistoryInput.Kind`), and a vault signed for the other one is refused.

## Start a fixture

Install the command with `go install ./cmd/vault-witness` or build the local image with
`docker build --target vault-witness -t kydrive-vault-witness:local .`. The witness image
runs as UID and GID 1000. For a container, mount owner-only durable state read-write, the
marker's directory as a second persistent volume (never the container's own layer, which a
recreate loses), and the signing and TLS files read-only. Listen on `0.0.0.0:9443` inside the
container.
Run the witness under a separate account with a private key file and a TLS certificate. The
witness signing key, accounts and storage should be independent of the KyDrive deployment.

- Run `vault-witness -generate-key -key-file /private/publisher.key` on the KyDrive machine.
  Save the printed base64 public key for the witness's `-publisher-key` flag.
- Run the same command with `/private/witness.key` on the witness machine. Set
  `KYDRIVE_VAULT_WITNESS_KEY` to the printed public key and
  `KYDRIVE_VAULT_PUBLISHER_KEY_FILE` to the absolute publisher key file path on KyDrive.
  Omitting both keeps the routes off.
- Set `KYDRIVE_VAULT_GATEWAY_KEY` to the vault gateway's relay admin public key ("Private
  staging gateway" below). Without it KyDrive refuses every edit relay check, since the
  history an edit adds could not be charged.
- Set `KYDRIVE_VAULT_WITNESS_URL` to the witness's HTTPS origin (loopback HTTP in
  development) to turn on the web vault ("Workspace vaults" below). Without it the web vault
  is off.
- The web vault needs KySignOn (`KY_KYSIGNON_ISSUER`): every open reads the account's seen-heads
  record at KyIdentity (rollback protection spec §4.2, §4.4) through KyDrive's relay
  (`/api/vault-seen-heads`). KyDrive keeps each SSO sign-in's KyIdentity access and refresh
  tokens, sealed under the deployment key, and attaches the access token; the page never sees it.
  Enable refresh tokens for the `kydrive` client in KyIdentity, or the record becomes unreadable
  15 minutes after sign-in until the user signs in again. Without KySignOn, `GET /api/vault/config`
  has no `identity_origin`, and the web client treats that as a configuration error: no
  encrypted workspace opens, even one this browser opened before, and every user sees "Encrypted
  workspaces can't open on this server: single sign-on is not configured". A local
  sign-in on a KySignOn deployment has no KyIdentity token, so the record is unavailable and the
  web vault stays closed for that user.
- KyIdentity rotates refresh tokens with no reuse grace window: a spent one presented again
  revokes the whole family. KyDrive therefore refreshes one sign-in at a time across all
  replicas, under a per-sign-in lock in the shared database (PostgreSQL: a session advisory
  lock; SQLite, always one process: an in-process lock), and uses a pair another replica already
  stored. A request waits at most 15 seconds for that lock, then gets 503 and retries; KyIdentity
  gets 10 seconds to answer. Before presenting the refresh token, KyDrive commits a claim on the
  sign-in's row; if the database refuses it, nothing is refreshed and the request gets 503. When
  KyIdentity answers `invalid_grant`, or the refresh fails in any way that may have spent the
  token (any other answer from the token endpoint, a proxy's 429 or 503 and 4xx errors included, a timeout, a
  dropped connection), KyDrive marks the sign-in, stops refreshing it and answers `sign_in_again`; the
  vault stays held and the page offers Sign in again. A claim that never completes (the database
  refuses the result after retries, or the replica crashes or loses its connection mid-refresh)
  ends the sign-in the same way on every replica, with no timeout, because its refresh token may
  be spent. Only that sign-in is affected; signing in again starts a new one. Only a refresh
  that never reached the token endpoint (discovery failed, or no connection could be made)
  keeps the sign-in and its pair. So does KyIdentity's 401 `invalid_client`: KyDrive's client
  secret is wrong, which KyIdentity checks before the refresh token. KyDrive then answers 503,
  logs an alert, and tries again after 30 seconds; correct the secret and the same sign-ins work.
  KyIdentity's own rate limit (429 `rate_limit_exceeded`), also applied before the refresh token
  is read, is handled the same way, without the alert. Its 503 `temporarily_unavailable` and
  `database_busy` keep the sign-in too, but only that sign-in waits: for the answer's `Retry-After`,
  and at least 5 and at most 30 seconds. After `temporarily_unavailable` the refresh
  token may have been spent; the next try then gets `invalid_grant` and the user signs in again.
- **Required deploy order for the release that adds refresh claims (migration 22).** A replica
  from before it does not read the claim, so during a rolling update it can present a refresh
  token that a new replica already spent, and KyIdentity then revokes that sign-in's family. Do
  not run the two side by side: scale KyDrive to one replica (or switch the Deployment to
  `Recreate`) for that release, then scale back. Hosted KyDrive renders two replicas with
  `RollingUpdate` (`maxSurge: 0`, `maxUnavailable: 1`), which overlaps versions, so this step is
  required there. Releases after it roll as usual. See [DEPLOYMENT.md](DEPLOYMENT.md).
- **Every folder change and file version names its place** (format 2 of the feed, `after`: the hash of the feed
  head it was signed for). KyDrive and every device take it directly after that head and nowhere else, so a save
  that was refused or whose answer was lost can never come later, and nothing has to be remembered about
  it. Stop all old replicas before the update. A page opened before it says "The server was updated after
  this page was opened. Reload the page to open encrypted files." **There is no way back to an older server**
  once somebody has saved in an encrypted workspace: it can't read the workspace any more. Changes from before
  the update stay valid.
- Writes KyDrive refused before that update are kept as cancellation evidence for good; new ones add none. The record's caps
  (the owner's option C, until KyIdentity's quota rises past 512 MiB) are 256 encrypted
  workspaces per account, 4096 evidence items per workspace (about 2048 refused or cancelled
  writes) and 5,632 per account for its lifetime. See "Record caps" under "Workspace vaults" for
  what a user sees at each cap, the recovery paths and `409 seen_heads_full`.
- `KYDRIVE_VAULT_SEEN_WITNESS_KEY` and `KYDRIVE_VAULT_SEEN_WITNESS_URL` (set together) are
  optional: they name the seen-heads witness, a second witness that signs the record (row 5,
  after launch). Unset, the record works without them: the web client reads it live on every
  open and its record pin is the only check on KyIdentity (the launch read rule).
- The vault routes take 4,800 requests a minute from one device, 30,000 from one organization (both
  over all replicas) and 24,000 from one address on each replica. The web client needs about 45 for a
  small file. Past a limit the answer is `429` with `Retry-After`, given before anything is done, so a
  client may send the same request again, newly signed. A `429` or `503` of KyIdentity's record keeps
  its own `Retry-After`. While it saves something, the web client waits and repeats such requests by itself. When
  it opens or reads something for a person, it waits after a `429` and starts that over.
- Set `KYDRIVE_CRYPTPAD_ORIGIN` and `KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN` together (with both vault
  keys) to CryptPad's two distinct HTTPS origins (matching `KY_VAULT_RELAY_ORIGIN` and
  `KY_VAULT_SANDBOX_ORIGIN`, separate from `KY_APP_URL`; loopback HTTP in development only). When
  set, KyDrive adds only those two exact origins to `frame-src` and `connect-src` in its app CSP
  (leaving guest/public pages, the whiteboard and unconfigured installs unchanged; no wildcards).
- Set `KYDRIVE_VAULT_DEPLOYMENT` (the deployment ID clients are configured with) and
  `KYDRIVE_VAULT_RESTORE_KEYS` (the operator restore public keys, standard base64, at most two)
  together to accept restore notices. Create a restore key on the offline signer with
  `vault-witness -generate-key -key-file <file>`; it is separate from the witness key. Without
  them a manager can only discard newer changes. `KYDRIVE_VAULT_RESTART_REPORT_URL` (https)
  and `KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE` send each restart to the fleet monitor's event
  log as `{org_tag, vault, restart_link, notice, time_ms}`. `org_tag` is a keyed hash of the org
  (HMAC-SHA256, 128 bits), stable per deployment, so the log can group an org's reports and tell
  vaults with the same ID apart without learning org IDs; its key comes from
  `KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE` or is derived from the deployment key. The log is an
  advisory trail: restarts are accepted without it, reports wait in KyDrive and are
  retried, and reports a restore lost while the restart stayed are sent again. Set it on hosted
  installs (startup warns without it) and alert on `[VAULT] ALERT` log lines. The divergence
  self-check (every 10 minutes) needs `KYDRIVE_VAULT_WITNESS_URL`; set
  `KYDRIVE_VAULT_WITNESS_PINS` (base64 SHA-256 of the witness TLS leaf's SubjectPublicKeyInfo,
  comma separated for rotation): the hosted build refuses to start without it. The pinned key
  must survive certificate renewal: renew with the same key (for lego, `renew --reuse-key`), or
  add the next key's pin before rotating. Install
  `docs/fleet-monitor/kydrive-vault-selfcheck.sql` on the cell's KyDrive database for the fleet
  monitor's collector, with the two pg_hba lines its header names (the role's peer allow for
  this database, then its reject for all others), and check on each DB node that the role
  cannot log in to another database or over TCP. Alert on `[VAULT] ALERT self-check:` lines and on a completion time older
  than 30 minutes; a sweep that is incomplete (it did not probe every fenced vault's future
  epochs), times out, fails or cannot poll the witness never moves it. The
  check is advisory: the witness signs heads, not absence, so it cannot catch a witness that
  lies about an unknown log, nor a KyDrive that lies to itself. After a restore, `kydrive-server vault restore-notices list -out
  drafts.json` drafts a notice for each fenced vault that lost heads or whole later epochs the
  witness holds, and marks a vault whose witness head diverges (`DIVERGED`) for investigation
  instead; sign it offline with
  `kydrive-server vault restore-notices sign -key-file <key> -in drafts.json -out signed.json`
  (record the printed batch digest), then load it with `kydrive-server vault restore-notices
  load -in signed.json`.
- Leave `KYDRIVE_KEY_STEWARD` unset or `off`. Any other value refuses startup: the Enterprise
  Key Steward is not built.
- Run the witness once with `-initialize -state-dir /private/state -marker-file
  /private/marker/witness.marker -key-file /private/witness.key -publisher-key
  <publisher-public-key>`. Keep the database on durable storage. The marker file must be
  outside `-state-dir` (the witness refuses otherwise), in an owner-only (`0700`) directory
  that is not a symbolic link, and outside every backup. Only one witness process may use a
  marker: it holds the directory locked.
- Put the marker on a different volume or disk from the state, one that state snapshots and
  backups never include. A VM, disk or volume snapshot restore that takes the marker back with
  the database defeats it: the witness then starts on the older database silently, and only
  device pins catch the rollback. The witness logs a warning at startup when the two share a
  filesystem.
- Serve with the same flags, replacing `-initialize` with `-listen <address> -tls-cert <chain>
  -tls-key <key>`. The listener requires TLS 1.3. The default bind is loopback. The witness
  accepts only the stored publisher and witness identities after initialization.
- A witness initialized before the marker existed refuses to start until it is upgraded once:
  stop it, run the same flags with `-restore` instead of `-listen …`, then serve.

Retain the publisher key separately from the KyDrive database backup. Keep both machines and
the trusted clients on synchronized clocks. A checkpoint counts while it is less than 5 minutes
old and at most 2 minutes ahead of the clock that checks it, on the server and on every client. A
computer outside that is told that its clock is wrong. If people with a correct clock are told so,
check the clocks of the KyDrive server and the witness first.

### Witness rollback and restore

Every head change bumps a counter in the witness database and then in the marker file, before
the checkpoint is answered. The witness refuses to start on a database behind its marker, or
with no marker, so a backup can never be served silently. `-restore` moves both past the
higher of the two, so the marker never goes down. A restore that may have lost heads (the
database is behind the marker, or a database with a counter has no marker) stamps every later
checkpoint with the restore's time (`restored_ms`, signed), and records the highest stamp in
the marker too so a later restore never moves it backwards; KyDrive then lets only a manager
reopen a vault it restored too (below). A replacement witness initialized during key rotation
alongside a KyDrive capsule restore uses `-initialize -restored` so its checkpoints carry a
non-zero `restored_ms` from the start. Devices keep the newest head they
verified per vault (`HistoryInput.Pin`, `Session.Head` in `pkg/vaultclient`; the web vault and
the separate-origin browser vault keep one per vault in the browser) and refuse a shorter or
forked log, whatever checkpoint a witness signs. A `Session` also never reopens a vault below
the head it opened, and a history without a pin is refused unless the caller sets `FirstOpen`
(a device that has never opened the vault). Native apps (kydrive-desktop) are protected only
once they adopt this `pkg/vaultclient` and store the pin; until then this stays a release gate
for them. The witness only ever holds heads KyDrive committed and signed receipts for,
so an intact KyDrive still holds every head a restored witness lost, and any device that
opens the vault forwards them. The threats, the alternatives and the residual (a device that
never saw the newer head cannot detect KyDrive and the witness rolling back together) are in
[the rollback design](superpowers/specs/2026-12-06-vault-witness-rollback.md).

**Tree and file rollback (the feed log).** The vault's feed (tree statements, version manifests
and restarts) is a witnessed hash chain too, one witness log per restart epoch
(`internal/vault/feed.go`). Devices forward KyDrive's feed receipts
(`GET /api/vaults/{id}/feed/receipts?epoch=&after=`) to the witness, keep the newest feed head
they confirmed per vault (the web vault: `kydrive-vault-feed:<user>:<vault>`), and refuse a feed
older than that pin or the witness's head (`Session.CheckFeed`), so a restored or dishonest
KyDrive cannot show older files or versions as current. After a KyDrive restore that lost feed
entries the witness saw, every member's device refuses the vault until a manager accepts the
restored copy: a signed restart (`POST /api/vaults/{id}/feed/restart`) that names the lost
range and starts the next epoch. Until then, or until a manager's device shows the witness agrees
with the restored feed (`POST /api/vaults/{id}/feed/confirm`, which a manager's web app sends
itself after replaying an unchanged membership), KyDrive refuses new files and versions in a
restored vault; other members see that it is read-only until a manager opens it. The design, threats and residuals are in the rollback spec
("Tree and file rollback: the feed log").

Keep apart: the witness signing key (offline escrow), the database backups, and the marker
(on the witness host, outside the state directory and the backups). Run each step as the
witness account.

1. **Database lost or damaged, host and marker intact.** Stop the witness and leave the
   marker alone. Delete any `witness.db-journal`, `-wal` or `-shm` file left in the state
   directory (they belong to the lost database), then put the newest backup at
   `<state-dir>/witness.db`, owner-only. Start it: it refuses and says how many head changes
   the backup lacks. Do not restore KyDrive. Run the
   serving flags with `-restore` instead of `-listen …`: it prints the loss, sets the marker
   and exits. Serve. Vaults that changed in the lost window refuse writes (409) until a
   member's device opens them and forwards the receipts; a device that saw a lost head refuses
   the older one.
2. **Witness host lost.** Verify clock synchronization (NTP) on the replacement host first.
   Rebuild it with the same key, the newest backup and a new, empty marker directory. It refuses
   to start (no marker); run `-restore`, then serve, as in 1. The refusal no longer measures the
   loss, so this step relies on the operator knowing the database is a backup, and the restore
   stamps checkpoints as lossy. If the witness key may have left the host, rotate instead:
   generate a new key, and `-initialize` a new database with a new `-marker-file` path in a new,
   empty owner-only directory (`-initialize` refuses an existing marker). **If KyDrive is also
   being restored from a capsule (step 3), pass `-initialize -restored`** so the replacement
   witness stamps its checkpoints (`restored_ms`) from the start; without `-restored`, an empty
   replacement has `restored_ms = 0` and would let a removed member reopen a restored vault at
   the old head. Set `KYDRIVE_VAULT_WITNESS_KEY` and ship the key to native apps through their
   signed configuration; devices forward every receipt again.
3. **KyDrive restored too.** Do 1 or 2 first and leave the witness running, then restore
   KyDrive ([RESTORE.md](RESTORE.md)). If step 2 rotated the witness key, `-initialize -restored`
   is required so the replacement witness stamps its checkpoints. A restore in 1 or 2 that lost
   heads (or `-initialize -restored`) stamped its checkpoints, and a vault whose capsule state
   predates that stamp is not reopened by the witness's head: only a manager may stage records,
   and a manager's device confirms the exact head it holds
   (`confirm_head`, `Session.ConfirmReplay`, "After a capsule restore" below). Records both
   copies lost exist only on devices: a device that saw them refuses the restored log, and a
   manager's native device that holds them replays and confirms them, past the witness's head;
   KyDrive then serves their receipts again and devices forward them to the witness.
   Then, for each vault whose files changed after the backup, a manager opens it in the web app
   and chooses **Accept the restored copy** (members see "These files are older than before"
   until then). A vault with no file changes after the backup opens with no restart. A backup
   older than an earlier restore works the same way: the restart skips the epochs the witness
   already holds (up to 64). If the vault's members did not change after the backup, the web
   app replays them itself first; if they did, a browser that saw the changes gives them back when
   it opens the vault, which must happen before the restored copy can be accepted.

Never copy an older database over a running witness, delete or edit the marker to make it
start, run `-initialize` to replace a database (it refuses while the marker exists), or back
up the marker with the database.

## Device protocol

The routes in `internal/api/vault.go` require a signed linked-device request. The authenticated
account establishes the caller's organization. Native clients read this scope from
`GET /api/vault/account`, then enroll or read public keys through the key routes.
The answer also names the server's trust values. An app built with its own compares them and
refuses a server that names others; it never takes them from there.
Enrollment is immutable, and the signed log pins each member's fingerprint. The client
checks the pins independently and creates and opens each age wrap locally.

### After a capsule restore

The restore reset marks every vault restored (`drive_vaults.restored` holds the reset's time).
A restored vault can still be read, but it refuses every write until a member replays it:
records, versions, uploads, deletions, editor binding and relay checks all answer 409
`Vault restored from a backup; replay its log`. `GET /api/vaults/{id}/records` then says
`"restored": true`, so that a manager's page replays first and only then brings the members up to
date with the workspace.

On a multi-tenant server a restored vault is closed for reading too, until both its members and its
files are confirmed (`restored` and `feed_restored` are clear): content, the tree, deletions, access
checks and editor bindings answer 409. The routes a device needs to repair it stay open to those
with access to the workspace: records, replay, feed
receipts, restore notices, restart and confirm. `GET .../feed` answers only managers meanwhile, and
everybody else with 409, as only a manager's device can confirm or restart it.
If no device holds the later records, staff can release the closed vault to one manager for 24
hours, to read only: rollback spec §5.4, and "Restoring a hosted database in place" in
[RESTORE.md](RESTORE.md) for the procedure.

- `POST /api/vaults/{id}/replay` takes `vault.Replay`: the records the device verified past
  the server's head (at most 256 per call, with a 1 MiB signed JSON limit), the signing
  keys their pins name, and a witness checkpoint. `Session.Replay(serverHead)` in `pkg/vaultclient` builds the batches from the
  vault the device has open; send them in order. Forward the records to the witness first, so
  the checkpoint names the device's head. The answer is the head plus `restored`: true while
  the vault still waits for the next batch.
- The web app keeps the newest history it verified for each vault, with its members' public keys
  and recovery chains, in IndexedDB (`kydrive-vault-history`). When that is longer than the
  server's, it verifies and opens its own at the witness's checkpoint and sends the rest. It
  never sends `confirm_head`, and no other app does yet: after a restore that took the witness
  back too, a vault whose members changed since stays closed in the web app. A wipe deletes them
  and leaves a mark that refuses later saves, also from another tab, until the account is linked
  again.
- The server accepts a replay only for a restored vault. Each record must extend the log in
  order, signed by a manager as the log stood before it under the key that state pins
  (`vault.Workspace.Verify`). A replayed `rekey` must match the target's stored recovery chain
  or a public proof in `recovery`, keyed by the rekey's sequence. The proof starts at the
  previous pinned key, validates its era start and each subsequent recovery authority
  transition for the same org and member, and ends at the replacement key. Self-rekey
  signatures use that replacement key. A caller absent from the batch's starting state and
  records can submit the terminal record in `membership`. It must name the caller and match
  the vault and org and the fresh checkpoint's exact log, sequence and hash. Each record's
  hash covers its state, including the generation recipient, `previous` and `name_index`.
- Batches are staged past the vault's head, where nothing reads them: until the staged log
  reaches the witness's head, the head, the listed records and every member's access stay the
  restored log's. A batch starts anywhere after the head, at most one past the staged tip, and
  replaces the staged records from there, so the true records replace a staged fork over as
  many batches as they need.
- The checkpoint must be issued after the restore and bounds each batch: one ending at the
  witness's sequence must end at exactly its head. That batch installs the staged log and
  clears the mark in one update. A replay that drops or forks a later `remove` never changes
  the vault, and the removal applies once the true log is installed. An empty replay clears
  the mark only when the staged tip is the witness's head. The normal commit's target-key
  checks do not apply.
- A replay brings back records, not public keys. A living member's own device enrolls theirs again.
  For somebody whose account is gone, `POST /api/vaults/{id}/keys` takes
  `{"keys":[{"user","key","chain"}]}` (at most 64, one for each person) from any member once the
  history is back: `chain` holds the person's public recovery records up to `key`, and the vault's
  records have to name one of its keys. Without a chain, `key` has to be the newest one they name.
  The server stores what it lacks, without a recovery copy, and passes over everything else: keys of
  people with an account, keys the records don't name, chains that aren't signed or don't join what
  it has, and a later record on its own that joins nothing. The web app sends them after a replay,
  and whenever it had to use a key it kept itself. For that it keeps everybody's records from the
  first one on, unless there are more than 256.
- Some limits. A key given without its chain is the newest that one vault names; if another vault
  names a newer one, that one fits only together with a chain that holds both. Records that a
  manager confirmed past the head of a witness that lost heads too name nobody here
  (`drive_vault_records.replayed` = 2): that manager could have made them. A key that such a record
  brought first counts for nobody in later records either. That mark is missing (1 instead of 2) on
  records taken back so before the release that has this route, and on those that a second restore
  lost together with their mark, if the witness knows them by then.
- A checkpoint stamped with a witness restore newer than any the vault's own state recorded
  (`restored_ms`; KyDrive keeps the newest stamp each vault saw while not restored) means the
  witness may have lost heads together with KyDrive: its head cannot say which is newest. Then
  only a manager may stage records at all (403 otherwise), and the mark clears
  only when a manager sends `confirm_head` naming the exact head to install (which must contain
  the witness's head). With records, the batch's end must equal `confirm_head`; with an empty
  batch, `confirm_head` must name a record between the restored head and the staged tip where
  the caller is a manager, and staged records above `confirm_head` are discarded.
  `Session.ConfirmReplay(history, serverHead)` builds the batches from the device's own
  records and the stamped checkpoint, sizing the final batch with `confirm_head` included (and
  splitting an oversized single final record into a staging batch plus an empty confirming
  batch). Because the witness never signed records past its checkpoint, a multi-batch
  `ConfirmReplay` requires the caller to be a manager for every batch (at the checkpoint's
  record when absent from an earlier batch, or at the batch end); a manager added or promoted
  only in a later batch is refused early by `ConfirmReplay`, and an earlier
  manager must confirm the vault. A member who is not a manager gets 403 for `confirm_head` or
  staging records. A manager removed in the lost window can still confirm the
  restored head; members' devices that saw the removal refuse that log (pins).
- If no device holds the later records, the vault stays read-only: there is no re-baseline.
  Keep the public recovery segments alongside retained vault history so that rekeys can
  be verified after target erasure. Replay uses those segments solely to validate history.
  It writes no account, directory key, recovery row or encrypted recovery copy. Ordinary
  access and account recovery use the live database.

### Recovery key and key replacement

Each account registers a recovery key when it enrols (decision D12, 12A + 12C). The format
and rules are in the vault design's "Recovery key" section; `pkg/vaultclient` builds and
verifies every record (`RegisterRecovery`, `ReplaceIdentity`, `RotateRecovery`,
`OpenRecovery`, `VerifyRecoveryChain`, `Session.Rekey`). The routes accept native signed
devices only: any `Origin` header, the staging browser origin included, is refused.

- `POST /api/vault-recovery` commits the next record of the caller's recovery chain with its
  copy: `register` (sequence 1, the account key), `rotate` (a new recovery key, signed by the
  old one) or `replace` (a new account key, signed by the enrolled recovery key). Each
  record also carries signatures by its new account and recovery keys. A replacement updates
  the enrolled key in the same transaction; `PUT /api/vault-keys` still refuses any other change.
- Enrol a new account with `register` alone: if it has no key yet, the server enrols the
  record's key in the same transaction, so it holds the key and its recovery, or neither. The
  same request again answers `204`; another key answers `409`. `PUT /api/vault-keys` first and
  `register` after still works. After a `409`, compare `GET /api/vault-keys/{user}` with your key:
  if another client set up the account first, keep yours aside, link again and restore the
  account's key. A client with several windows makes the key in one of them at a time.
- `GET /api/vault-recovery` returns the caller's newest record and copy. Only the newest copy
  is kept, so a rotation deletes the copy the old recovery key opens.
- `GET /api/vault-recovery/{user}/records` returns an account's signed chain, without copies,
  to accounts in the same org, in pages of at most 256 records with `"more": true` when another
  follows. `?key=<fingerprint>` starts at the first record holding that account key (the era of
  the caller's pin); `?after=<sequence>` continues. Pass every page to `VerifyRecoveryChain` or
  `HistoryInput.Recovery`. A chain holds at most about 4,100 records (DB-M2 in the vault design).
- Commits and fetches are limited to 10 per account per hour and every attempt, refused or
  not, is audited (`vault.recovery_commit`, `vault.recovery_fetch`). Committed changes are also
  drive events (`vault.recovery_register`, `_replace`, `_rotate`). There is no step-up: device
  linking already requires it, bearer devices have no session to step up, and the copy opens
  only with the offline recovery key.
- `PUT /api/vault-keyring-envelope` (hosted service only, `404` elsewhere) replaces
  `keyring_envelope` on the caller's newest record, for a browser whose account got a new
  keyring key: `{"head": "<SHA-256 of the newest record, hex>", "keyring_envelope": "<base64>"}`.
  Nothing else changes: no record is added, and the account key, the recovery key and the copy
  stay. It takes the browser session with its CSRF token, the signed request of a linked browser
  of the same account, and a fresh confirmation for the action `reseal`. `409` means that another
  record is the newest by now, or that it has no envelope to replace. It counts towards the limit of commits and is audited
  (`vault.recovery_reseal`).

The server stores only age ciphertext to an ML-KEM-768 + X25519 recipient; it refuses a copy
in any other form. After a replacement the server refuses records and revisions signed by
the old key, and by the new key wherever the log still pins the old one, except a `rekey`
record. A `rekey` re-adds one member under their enrolled replacement key and rotates the vault
key. A manager signs it after verifying the member's chain from the fingerprint the log pins;
for the member's own replacement, the new key signs and the client unwraps with the recovered
old key. Clients pass members' chains in `HistoryInput.Recovery`: older records verify
against the chain's earlier keys, and a `rekey` verifies only when the target's chain moves the
pinned key to the new one, so a server that enrols its own key cannot forge a self-rekey.

A manager submits a signed record to `POST /api/vaults/{id}/records`. Membership, key
rotation and the new head commit together. The response carries a publisher receipt. On a
lost response, a current member can fetch missing records and receipts with
`GET /api/vaults/{id}/records?after=<sequence>`, verify them, and resume from the last record
returned. The witness accepts receipt arrays at `POST /v1/logs/{log}` and serves the latest
signed checkpoint at `GET /v1/logs/{log}`. The client reaches that independent origin
directly and verifies its pinned key. The witness receives only opaque links and signatures.

`POST /api/vaults/{id}/check` checks the caller's membership, edit role if requested, and
the exact head signed by the witness within the last five minutes (dated at most two minutes
ahead). KyDrive refuses the old
head as soon as it commits a membership change. A trusted client also verifies the member
signature chain, the recipient and the independently witnessed head before using a wrap.
A fresh checkpoint cannot substitute for the member-signature checks.

## Workspace vaults

[The contract](superpowers/specs/2026-12-04-workspace-vaults.md) lets the web app open My files
and every shared workspace as a vault. With both vault keys set and no staging origin, the app's
own origin is the vault browser origin: the browser links with the PKCE approval
(`platform: "vault-browser"`, `redirect: "<origin>/"`), exchanges the code at
`POST /api/vault-browser/token` and signs every vault and recovery request from that origin.

- `GET /api/vault/config` (session): `enabled`, `witness_key`, `origin`, `steward: false`.
- `GET`/`POST /api/vault-witness/{log}` (signed device): forwards to `<witness>/v1/logs/{log}`,
  1 MiB each way, 10 s, no redirects, no cookies or credentials. `KyDrive-Vault: <vault ID>` says
  whose log it is: the vault's membership log or one of its feed logs. Any other log, and a vault
  the caller is not in, gets 404; without the header, 400. The client verifies every
  checkpoint against the witness key.
- `PUT /api/vaults/{id}/workspace` `{"workspace": "<id>"}`: binds a vault with no versions,
  uploads or editor bindings to a workspace with no files that the caller manages, in the same
  org, for good. The vault's quota moves to the workspace. Audited `vault.bind_workspace`.
  Unfinished uploads of files that are not encrypted are cancelled, and what was sent of them is deleted.
- `GET /api/vaults/{id}/workspace-members`: the workspace's entitled accounts, groups expanded,
  with workspace roles. `gone` names the vault's members whose account was
  erased or, on a self-hosted server, deleted. A record with a new vault key is answered 409 while it wraps that key for one of them, unless it removes one:
  remove them first, one record each. A manager's own `rekey` is taken too while no other manager can
  sign (none with an account in use, the manager's role in the workspace and the key the log names). `replayed` has the sequences of the vault's records that a restore
  lost and a device gave back. A client that keeps the members in step with this list must not
  undo what such a record took away (a removal, a lower role) unless a manager confirms it: after a
  restore the list is that of the backup.
- In a bound vault a membership record never adds someone without workspace access or gives a
  vault role above the workspace role, and only a workspace manager signs one. A member who
  loses access gets nothing of the vault, its records included (403). The workspace refuses plaintext with 409 and the code `workspace_encrypted`.
- Deleting a bound workspace is always recoverable; purging it deletes the vault.

### People folders

On a multi-tenant server people can share an encrypted folder with each other, without a workspace and
without an administrator. Such a folder is a vault of its own kind, which its founder signs and nobody
can change later. Its managers decide who is in it. There are no public links from it and no group is
ever added to it.

`KYDRIVE_PEOPLE_FOLDERS=true` lets people make them. It is off by default. **Switch it on only when
every replica runs a release that has it, and don't go back to an older release afterwards.** An older
replica can't add to such a folder (the database refuses it), but it knows neither who has left nor
which folder is deleted. Switched off again, nobody makes a folder or gets into one; the
folders that exist go on.

The sidebar lists them under **Shared folders**. **New shared folder** asks for a name and the people in
it, all encrypted before anything leaves the browser.

- **Letting somebody in** always takes a manager's click beside that person's name, address and key
  number. The browser signs for exactly the key it showed. It never lets in a person for whom it has seen
  another key, and it adds or raises nobody by itself, whatever the server lists. Somebody who was chosen
  with a new folder and couldn't be added is kept with the key they were chosen with; if another one is
  shown later, a manager confirms it first, and gives the role again. Name and address come
  from the server, so only comparing safety numbers proves who somebody is. Someone who never opened
  Drive has no key yet and must open it once first.
- **Removing somebody** makes a new key in the same step. They keep what they already had. **Removed** is
  said only when the witness has signed the new list.
- **Leaving:** whoever leaves can open nothing more, also in an editor that is open. They still know
  the key, so from then on the others only read, until a manager's page has made a new key without
  them, which it does by itself as soon as one opens the folder; it says whom it took out. The same
  holds when an account is erased. An upload that was under way waits for the new key and is encrypted
  again with it; it ends if its page leaves the folder or if nobody manages the folder any more. If its
  page was closed meanwhile, the folder says which file to choose again. A paused or disabled account
  keeps its place. The only manager must choose another one before leaving. When the last person
  leaves, the folder is deleted.
- **Without a manager** (the account was erased): the folder stays open for reading. Somebody has to copy
  the files into a new folder. Name a second manager in time.
- **Deleting:** a manager deletes a folder and can take it back until the server's trash age is over.
  After a restore that time starts again.
- **Storage:** the folder counts towards the organization's storage and in nobody's My files.
- **Limits:** an account can be in 256 encrypted folders and workspaces together. The first try to open a
  folder on a new device asks whether to go on, as for a workspace.
- **After a restore:** nobody can leave or delete the folder before its list of members is back. Any
  member can open it again for reading, if nothing that a member signed is missing. Saving waits until
  a manager has confirmed who is in it: whoever left or was removed after the backup may be in it
  again, and the server can't know. The confirmation names the list by the hash of its signed head
  (`feed/confirm` with `members`) and is refused if that list has changed meanwhile. A manager's page
  shows the list, with **Remove** beside each person, and **These people are right**; until then nobody
  can be added, get another role or rename the folder. Accepting lost files doesn't replace it. Without
  a manager the folder stays readable, and nobody can save in it.

### Record caps

Every seen-heads entry carries every vault's slot and the account's whole cancellation evidence,
and nothing is ever removed from it (the floor rule). The caps keep the largest entry and the
bytes KyIdentity retains in bounds. They are the owner's option C (18 Dec 2026), kept until
KyIdentity's per-account retention quota rises past 512 MiB (KyIdentity #473). Only refused writes from
before changes named their place count (format 2, above), so no workspace or account gets nearer to
the two evidence caps. To see before the update who is near them, count what KyDrive refused in the last
30 days:

```sql
SELECT org_id, vault_id, user_id, count(*) FROM drive_vault_intents WHERE state = 'cancelled'
GROUP BY 1, 2, 3 ORDER BY 4 DESC LIMIT 10;
```

| Cap | Value | Buckets |
|---|---|---|
| Vaults per account (`MaxSeenVaults`) | 256 | slots padded to 16, 64 or 256 |
| Evidence items per vault (`MaxSeenVaultEvidence`, and the local list's `MaxCancelled`) | 4096, about 2048 refused writes | |
| Evidence items per account, lifetime (`MaxSeenEvidence`) | 5,632 | items padded to 64, 256, 1024, 4096 or 5632 |

The largest entry (256 slots, 5632 items) is:

| Quantity | Bytes |
|---|---|
| Sealed | 338,423 |
| As base64, as KyIdentity stores it | 451,232 |
| Receipt (the signature as base64) | 4,520 |
| Counted against the quota (base64 + receipt, KyIdentity #473's measure) | 455,752 |

Today KyIdentity's `stored_bytes` counts the 451,232 alone, so 455,752 is the upper bound. A
full log is 512 entries, its rollover and the next log's first entry (514), and a device pinned
in the older log keeps both logs retained: 2 × 514 × 455,752 = 468,513,056 bytes, 87.3% of the
536,870,912-byte (512 MiB) quota. Every log also starts with its anchor, a link whose sealed body is the
60-to-100-byte anchor text, so two retained logs add under 1 KiB.
The sealed-entry limit (2 MiB as base64) is unchanged. `TestSeenSizesAgainstKyIdentityLimits`
fails if the model changes. The web client gets the caps from the WebAssembly (`seenLimits`).

- **256 workspaces.** Before it creates a vault the web client reads the record live
  (`rollbackUsage`); with 256 vaults recorded it creates nothing and says "This account has
  reached its limit of 256 encrypted workspaces." A vault the full record has no slot for (two
  tabs racing past the check, or an invitation) never opens, with the same message. Vaults the
  record holds keep working.
- **4096 items in one workspace.** The workspace is read-only (`too_many_cancelled`): its files
  list and download, every open still checks the feed and a fresh record, and writes are refused.
  The intent, the list and the evidence are kept. The recovery is a reseed: a manager moves the
  files to a new workspace, which starts with no items of its own. **It works once per account.**
  The old workspace's 4096 items stay in the account's 5,632 for its lifetime, so every workspace
  of the account, the reseeded one included, then shares the other 1,536 items: about 768 refused
  writes. A second workspace can never reach its own cap, and past the account's cap there is no
  recovery at launch (below). The read-only messages say so (`RESEED_ONCE`).
- **The hold.** A cancellation the record cannot take (either cap, or this device's full list)
  is never replaced by the head alone, since another device, with neither the intent nor the
  evidence, would then accept the cancelled write if it landed later. The device records the
  workspace's hold instead: one byte in its slot (`SeenSlot.Held`), so it never meets a cap.
  From then on every device of the account shows the workspace only at the held head, read-only
  (`vault_held` on a device without a cap of its own), and refuses any other feed
  (`past_hold`), the cancelled write's included. The floor rule keeps the hold and its feed head
  in every later entry. Only the reseed or the record reset (K1 to K4, below) ends it: the
  reseeded workspace's slot starts unheld, and the old workspace stays held.
- **5,632 items in the account.** The workspace whose cancellation is past it is read-only the
  same way (`account_too_many_cancelled`), but a reseed does not help: the old workspace's items
  stay in every entry, so the new workspace's first cancellation is refused too (vaulttest
  `evidence/account-cap-survives-a-reseed`). Workspaces that need no new cancellation keep
  working. The recovery is the record reset below.
- **Recovering from the account cap (record reset).** The account owner resets the record at
  KyIdentity with the same key (KyIdentity `docs/SEEN-HEADS.md`, "Reset"; KyIdentity #473
  §7.5). Nothing is deleted on any device, and no workspace is moved. In order:
  1. **Check it is the cap.** The user sees "This account has too many cancelled changes across
     its encrypted workspaces…" on a workspace that needs a new cancellation. Another message is
     another problem; do not reset for it.
  2. **Tell the owner what it costs** (step 6): every workspace then opens on each device with
     "Nothing earlier to compare with" until that device has opened it once, and the record no
     longer holds the cancellations only other devices knew. Each device still refuses files
     older than it saw itself.
  3. **Reset.** On the workspace that shows the cap message, the user chooses **Reset device
     record…**. The dialog repeats the cost from step 2; **Sign the reset** has this browser sign
     the reset with the account's vault signing key, which never leaves the browser (WASM
     `seenOp` with `Op: "reset"`, `vaultclient.SeenResetOp`). The signature is over `reset`, the
     next generation and the pinned key's own fingerprint (KyIdentity `docs/SEEN-HEADS.md`,
     format pinned by `pkg/vaultclient/testdata/seen-reset-op.json`, which KyIdentity verifies
     too). The browser refuses to sign when the record is unreadable, empty, pinned to another
     key, or at a generation below this device's floor. **Continue to KyIdentity** then opens
     KyIdentity's `/seen-heads-reset` page with the key and signature in the URL fragment, which
     no server receives. There the owner signs in to KyIdentity if needed, confirms and passes
     step-up for this operation, and the page sends `DELETE
     /api/user/keyring/seen-heads/record-key` with `{new_key, signature, keep_key: true}`.
     KyIdentity refuses `keep_key` unless `new_key` is the pinned key, so the link resets only the
     record its own key signed, and a KyDrive token cannot reach the endpoint. KyIdentity
     compacts every log (the rows are kept, their entries dropped), clears every device pin,
     raises the record's generation and sets `new_log_required`. The reset also revokes the
     account's KyDrive identity tokens, so the user signs in to KyDrive again. A signed link stops
     working once anything changes the record's generation; sign a fresh one. Tests: KyIdentity
     `TestSeenHeadsRecordResetFromKyDrivePage` (session, step-up, key binding, refusals, new log,
     old-log replay refused), vitest `record reset` in `web/src/vault/seen.test.ts` and "offers
     the owner the record reset at the account cap" in `web/src/vault/vault.test.tsx`.
  4. **Re-check each device.** Every device that opened a workspace before is now refused ("Can't
     check this workspace against your other devices"): its record pin names a compacted log.
     On each device the user chooses **Re-check this device** and confirms. The device forgets
     its record pin only; its workspace floors, its cancelled lists and its generation floor stay.
  5. **First open starts the new log.** The first device to open a workspace after its re-check
     reads KyIdentity's `410` for the old log, whose body names the head, the same record key and
     `new_log_required` (KyIdentity S1). It writes log `head + 1`: the log's anchor at sequence 1,
     then a first entry without continuity holding this workspace's floor and this device's
     cancelled list for it (K1). The held cancellation is recorded, the new log holds no
     workspace's hold, and writes work again.
  6. **The other devices** re-check too, read the new log and add each workspace's floor and
     cancelled list as they open it: on a log without continuity, a device publishes every
     completed cancellation of the workspace it opens that the log lacks (vaulttest
     `reset/devices-put-their-cancellations-back`). A workspace with no local floor on a device shows "Nothing
     earlier to compare with" (Open or Cancel) once.

  What stays refused: a server serving the old log again (a replay of the record from before the
  reset) is refused, because KyIdentity refuses appends to a compacted log and each device's
  record pin moves to the new log at its first open; any feed older than a device's own floor is
  refused as before; a device whose generation floor is above what KyIdentity serves refuses, and
  a re-check does not change that (the operator's `seen-heads-raise-generation` does). What the
  reset gives up: cancellations only another device knew, the holds other devices recorded for
  them, and the evidence of workspaces already reseeded, are no longer in the record until a device that holds them opens that workspace, so
  for those writes the assurance is the reduced one of a record without continuity. The items
  count again from what devices re-record, so an account whose devices still hold more than
  5,632 items across the workspaces they open reaches the cap again; managers should move users
  off abandoned workspaces rather than open them. vaulttest `reset/account-cap-recovers` runs
  the whole procedure (cap reached, reset, refusal, re-check, new log, writes recorded, a second
  device, the old log replayed and refused), in Go and in the browser.
  A reset changes nothing for a device that has not re-checked: it stays refused, which is the
  safe failure. A device whose start stopped after the anchor finishes the log at its next open, but only when
  the log before it is gone (a reset or discard compacted it), and refuses it when the seen-heads
  witness holds anything in that log but its anchor (vaulttest
  `discard/start-cut-short-witness-past-the-anchor`). An ordinary rollover or rotation
  cut short after its anchor leaves the older log live; a device refuses that record rather than
  start a log without continuity (vaulttest `record/rollover-cut-short-after-the-anchor`).
- **`409 seen_heads_full`.** KyIdentity refuses an append when the account's retained bytes are
  used up. Its live-pin (64) and device-row (256) limits refuse only a pin, never an append, so
  they cannot keep a cancellation out of the record. A device must handle it whatever the caps are: a
  stale device pinned in an older log keeps that log retained until it moves its pin or is
  unlinked (by itself, or after 90 days idle), so more than two logs can be retained. The device
  stores the cancelled list and keeps the intent before the append, so nothing is lost
  (`record_full`).
- **A full record and a cancellation.** Holding the vault on the cancelling device alone is not
  enough: once space is freed, another device that never saw the cancellation would accept the
  cancelled write if it reached the feed first. So a cancellation KyIdentity refuses for space is
  recorded from KyIdentity's **cancellation reserve**, a fixed allowance past the account's
  limit (and past the org and instance budgets) for appends that only record a cancellation.
  The device claims it in two tiers, the record key signing the claim:
  1. `evidence` (4 MiB past the limit, nine entries at the largest buckets): the evidence alone,
     every slot unchanged, or the vault's hold past a cap.
  2. `hold` (a further 2 × (2 MiB + 8 KiB), kept for this one entry): when the first tier does
     not fit, one entry that holds every vault of the account. Other vaults keep their recorded
     heads; the cancelling vault is held at the head this open verified, as an ordinary publish
     would record it, so its files still show read-only.
     After it no cancellation needs space, since every vault's hold refuses its cancelled
     writes, so the tier always takes it. Every workspace of the account is then read-only on
     every device (`vault_held`) until a reseed or the record reset, as for any hold.

  The conformance suite checks both tiers with two devices, freeing the space before the second
  device is served the cancelled write (`full/reserve-records-the-evidence-two-devices`,
  `full/past-the-evidence-reserve-every-vault-is-held`). **The reserve is required.** Every
  KyIdentity seen-heads read names its tiers (`"reserve": ["evidence", "hold"]`); against one that
  does not, no workspace opens (`reserve_missing`, "Encrypted workspaces can't open on this
  server… Tell your administrator to update single sign-on"), as for a missing `identity_origin`.
  Such a KyIdentity would refuse the claim, so the cancellation would stay on the cancelling
  device, and another device opening after space is freed would accept the cancelled write
  (`full/without-the-reserve-no-device-opens`). Deploy KyIdentity with the reserve before this
  KyDrive. If the reserve was spent on other content, the claims get `409` and the cancelling
  device stays held as below (`full/reserve-spent-the-cancelling-device-stays-held`).
- **Evidence published later.** When the cancelled write reaches the feed after the evidence
  append failed, the device publishes the stored evidence then; past a cap it holds the vault at
  the recorded head instead, from the reserve if the record is full, and never publishes neither
  (`evidence/pending-past-the-cap-holds-the-vault`).
- **While the record stays full.** If the record already holds the head, the files show
  read-only and writes are refused; otherwise the workspace stays closed. Either way every open reads the record again,
  and once space is freed (an unused device removed, another device's pin moved on, the idle
  unlink, or a larger quota) the next open publishes what was held. A fresh device shows only
  heads the record already holds while it is full. The message is KyIdentity #473's §8.6: "This
  account's device record is full… Remove devices you no longer use, or ask your
  administrator", or for an `org` or `instance` scope, "Your organisation's device records are
  full… Tell your administrator."
- **Cost.** An open against the largest record, with this device's list full, takes 62 to 81 ms
  in Chromium and the WebAssembly instance stays at 40 MiB; the launch budget, asserted in CI
  (`TestWebSeenCost`), is 500 ms and 200 MB. A device pinned far behind verifies every entry
  from its pin: one KyIdentity page of 64 largest entries takes about 0.65 s and 20 MiB sealed,
  so a full log behind is about 5.2 s and 165 MiB held at once (`TestWebSeenCatchUp`, reported,
  not budgeted).

## Stage the browser sign-in

The standalone `cmd/vault-browser` site is a staging fixture for disposable accounts and
data. User-facing decryption follows Q13 through signed native apps and a signed browser
extension. See [the extension design](superpowers/specs/2026-11-28-vault-browser-extension.md).

Choose a trusted editor HTTPS origin with deployment control separate from KyDrive.
Start at that origin directly. Its publisher controls the code that handles vault keys
in the browser. Set `KYDRIVE_VAULT_BROWSER_ORIGIN` to that origin on staging KyDrive
along with the two vault keys described above. Only a `-tags kye2e` test build accepts it;
every release build and image refuses it at startup (`scripts/check-release-image.sh`). Development accepts separate loopback HTTP
origins. The browser's linked device works only on the vault API and uses a request signature.

Build the site from the repository root. Supply the public witness key from its independent
setup. The site pins this key in its own configuration.

```sh
scripts/build-vault-browser.sh /absolute/site/output \
  https://drive.example.test https://witness.example.test "$WITNESS_PUBLIC_KEY"
```

Serve the output at the editor origin root with `application/wasm` for `vault.wasm`.
Set a no-referrer policy and use a CSP with scripts from the editor origin,
`'wasm-unsafe-eval'` for WebAssembly and network connections to the editor, KyDrive and
witness origins only. At the witness HTTPS edge, allow that editor origin **without
cookies** for GET and POST to `/v1/logs/` and the Content-Type preflight. Set `Vary: Origin`
on those responses. The witness retains its own signing key and durable database.

With a fresh staging account, link from the editor, approve in KyDrive, and set a passphrase.
The browser seals its key material locally and publishes only the public member key. Create a
personal vault and reopen it after a reload. Each linked browser displays its account ID and
key fingerprint. Confirm a second browser's fingerprint independently before adding it as an
editor. Give the editor the vault invitation through the trusted channel used to verify the
manager. The invitation pins the manager's genesis key. Opening verifies the full signed chain,
member pins and the current witness checkpoint before unwrapping the vault key.

Save and open a selected file revision in either browser. Removing the editor rotates the
vault key and preserves earlier revisions for the manager. Use disposable profiles and accounts.
Existing-key import and browser key recovery remain open.

```sh
(cd web && npm ci && npm run build)
KYDRIVE_VAULT_BROWSER_FIXTURE=1 go test -race -count=1 -v -timeout=5m \
  ./internal/api -run '^TestVaultBrowser(PersonalVault|Scope)$'
```

Add `KYDRIVE_VAULT_BROWSER_GATEWAY=1` to exercise the two linked browsers through the
pinned private CryptPad relay. The test signs and unwraps the document binding in the
browser, sends room traffic, and checks that the removed member's open socket closes.

For live DOCX, XLSX or PPTX co-editing, also set
`KYDRIVE_CRYPTPAD_INTEGRATION_FIXTURE=/absolute/prepared-proof` to the pinned asset bundle
described below. Stop the preparation relay first. The test launches both trusted asset
origins and a separate private relay. It builds the vault site with the two optional
`CRYPTPAD_ORIGIN GATEWAY_ORIGIN` arguments and uses its **Edit together** and
**Save encrypted Office revision** controls. The vault site's CSP needs `frame-src` for
the trusted CryptPad origin. The asset host serves the local, verified CryptPad 2026.10.1 assets with
the scoped patches in `deploy/vault-browser/cryptpad-patches.mjs`. Its network policy
allows the gateway over HTTPS and WSS.

Enter the encrypted file ID and source revision in the first linked browser and select
the matching **Office format**. Wait for the editor to be ready before joining from the
second linked browser, using the same file ID. The first browser provisions an editor binding
and uploads an encrypted checkpoint. Collaborators use the format in the verified binding
and open its encrypted checkpoint and history. Bindings without a format open as DOCX.
A DOCX-only staging browser refuses the newer XLSX and PPTX binding shape. Saving converts the live document in the browser and appends a signed, encrypted
KyDrive revision. When opening a revision directly for download, choose its Office format
for the download filename. On a new membership head, start the next binding from the latest
verified export and select its format again.

Run the proof once per format. Supply the synthetic `fixtures/edit.docx`,
`fixtures/budget.xlsx` and `fixtures/deck.pptx` from the prepared proof bundle.
Each run exercises both editors, room reopen, lease renewal, encrypted export and revocation.

```sh
for format in docx xlsx pptx; do
  KYDRIVE_VAULT_BROWSER_FIXTURE=1 KYDRIVE_VAULT_BROWSER_GATEWAY=1 \
    KYDRIVE_VAULT_OFFICE_FORMAT="$format" \
    KYDRIVE_CRYPTPAD_INTEGRATION_FIXTURE=/absolute/prepared-proof \
    go test -race -count=1 -v -timeout=5m ./internal/api \
      -run '^TestVaultBrowser(PersonalVault|Scope)$' || exit
done
```

## File versions and editor sessions

A linked device uploads binary age ciphertext to
`PUT /api/vaults/{id}/files/{file}/versions/{revision}`. Send URL-safe unpadded base64 JSON
in `KyDrive-Vault-Revision` and `KyDrive-Vault-Checkpoint`, and `KyDrive-Vault-Format: 2` with this and every
other vault request. The signed revision commits
to the ciphertext's size and SHA-256, organization, vault, file, revision, generation and
head, and in `after` to the hash of the feed head it is added after: with another head by then the answer is
409, and the same ciphertext is signed again for the new one. Versions begin at 1 and advance by one. An existing revision only acknowledges a
retry of the same signed contents. KyDrive seals the ciphertext again in the normal blob
store and includes it in local bulk backup and orphan accounting. This single-request route
takes up to 32 MiB of ciphertext. The staging browser reserves 16 KiB of that limit for age
framing and verifies the ciphertext size before signing.

Larger versions use a resumable session, up to `KYDRIVE_MAX_FILE_SIZE` (10 GiB by default).
Send `{"number": ..., "size": ..., "digest": ...}` of the ciphertext to
`POST /api/vaults/{id}/files/{file}/uploads`, which reserves the room and returns a session ID. Nothing is
signed yet. Send chunks of up to 64 MiB to `PUT /api/vault-uploads/{sid}` with
`Content-Range: bytes start-end/total`. A conflict returns the offset to resume from in
`Upload-Offset`, and `GET /api/vault-uploads/{sid}` reports `received`. Finish with
`POST /api/vault-uploads/{sid}/complete`, the revision signed for the feed's current head
(`KyDrive-Vault-Revision`) and a fresh `KyDrive-Vault-Checkpoint` for the members' head it names. The server streams the staged bytes and commits only if their SHA-256 and size
match the signed revision. The caller must still be an editor, and the head must be current
under a fresh checkpoint. A mismatch or a quota refusal discards the
session. Any other refusal keeps it: after a 409 read the feed, sign the revision again and complete again. `DELETE /api/vault-uploads/{sid}`
cancels. A session answers only the account and linked device that opened it, and it
expires after 24 hours.

Vault ciphertext counts against a workspace quota: the founder's My files, set when the
vault is created. That holds until the workspace itself becomes a vault. The charge covers
stored versions, committed editor checkpoints, checkpoint uploads in progress and the full
size of every open upload session. Hosted organizations draw on their storage grant
instead, as ordinary files do.

CryptPad room history counts too (decision 9A). The pinned relay (CryptPad 2026.10.1,
`cryptpad-server` 1.0.7) stores each room as `datastore/<id[0:2]>/<id>.ndjson` and
`<id>.metadata.ndjson` (`build/storage.worker.js:2025-2033`). Its anonymous `GET_FILE_SIZE`
RPC returns the sum of both files (`channelBytes`, `storage.worker.js:2828-2855`). The
gateway keeps its own relay session, which no client reaches. After each write or join it
measures the room and sends the size to `POST /api/vault-relay/gateway`. That request is
signed with the gateway's Ed25519 key (`KYDRIVE_VAULT_GATEWAY_KEY` on KyDrive). KyDrive
keeps the size on the room's row in `drive_vault_rooms`, so it belongs to one binding,
vault and workspace. It never lowers a size: under the gateway's command list, a bound
room's history only grows. Integrated eviction is off by default (`server.js`), and
`TRIM_HISTORY`, `CLEAR_OWNED_CHANNEL` and `REMOVE_OWNED_CHANNEL` are account RPC, which the
gateway refuses. A client therefore cannot forge a size, since it lacks the key, and cannot
lower one. Each edit relay check carries the size of the frame. In the transaction that checks
the quota, KyDrive reserves the frame on its room (`history_pending`). Every quota check,
including checkpoint and ciphertext uploads, counts measured and reserved history, so
concurrent writes cannot spend the same space. A measurement's growth releases as many
reserved bytes. A reservation no measurement covers expires after two minutes: by then its
frame has landed and been measured, or it was lost. Each sync answers with the rooms that
still hold reservations, and the gateway measures them again, so a gateway restart loses
nothing. The gateway measures queued rooms 256 at a time in turn, so busy rooms cannot starve
the rest. KyDrive refuses a frame that does not fit the quota. A room already over quota
refuses every write and still opens read-only. Without a gateway key, KyDrive refuses every
edit relay check. The per-message framing CryptPad adds (about 170 bytes, more than the
frame's own envelope) can release a little more than the frames that landed, so a write can
pass the quota by at most that much.

A purge, or the trash age, deletes the file's bindings, and with them their rooms' history
charge. The rooms stay retired (`drive_vault_retired_rooms`), so no binding can name them
again and the gateway never serves them. KyDrive's sync answer lists retired rooms the relay
still holds. The gateway deletes each one with CryptPad's admin `REMOVE_DOCUMENT`
(`build/core.js:4951`, `build/storage.js:10790`), which unlinks both files and disconnects
any member. It then confirms the deletion in its next sync. The relay lists the gateway's
key in `adminKeys` (`deploy/vault-gateway/relay-config.js`). A frame the gateway authorized
before the purge committed can still land after the deletion and recreate a short channel.
No binding can name it, so it is never served, but it stays on the relay disk (unproven how
often this happens).

A vault's files and folders form a tree (the vault design's "Encrypted tree (S2)"). A
linked device of an editor or manager changes it by posting `{"op": ..., "checkpoint": ...}`
to `POST /api/vaults/{id}/items/{item}`. The op is a member-signed tree statement
(`vault.Deletion` with a `kind`): `create` or `move` with the new parent, the client-sealed
name and its keyed tag, or `trash`, `restore` or `purge`. It names the current membership
head and a single-use nonce, chains to the tree head by `sequence` and `previous`, and names the feed head it
is added after (`after`). A statement built on a stale tree or feed head gets 409; read the feed and rebuild it. Trash, restore and
purge can also be posted as `{"deletion": ...}` to `POST /api/vaults/{id}/files/{file}/deletions`.
Revision 0 means the whole item, and a purge of revision n removes one older version. Editors
trash and restore; only a manager purges.

The ordinary rules apply. A trashed item still counts against quota, takes no new version and
can be restored. A folder's trash covers its subtree. Only a trashed item can be purged, and
purging a folder purges its subtree. The drive-wide trash age, or a shared workspace's own,
purges trashed vault items hourly, and the trash statement covers that purge. A purge removes
the versions, editor bindings, checkpoints and open uploads of its files and releases their
quota.

A file's first version may be stored before a `create` places it. If no member places it within 30
days (counted anew after a restore, and while the organization is stopped, the workspace is in the
trash or a restore is being checked), the
server deletes it: nobody can see it, and it counts against the quota. Its ID can't be used again,
so a late `create` or first version gets 409.

Every save in a vault, a version as well as a statement, takes the one place after the feed head, so two at
the same moment mean a 409 for one of them. A device avoids that by asking for its turn before it reads the
feed: `PUT /api/vaults/{id}/turns/{turn}` with a UUID it makes up for this save. `{"yours":true}` lets it go on;
`{"yours":false,"ahead":n}` says how many come first. Ask again after 0.2 s, growing to 1 s: a device
that has not asked for 3 seconds loses its place. Renew a turn every 5 s while saving (it ends after 15 s
without, and after 2 minutes in any case), and give it back with `DELETE` on the same path. A new file
and its `create` belong in one turn; send all of the upload but its end before it. A turn is a courtesy and
gives no right: nothing refuses a save without one, so save anyway when the route answers an error or after
a minute, and treat a 409 as above. One vault takes about 30 new files a minute, whoever saves them.

The turns are in the table `drive_vault_turns` (drive schema 65). **Stop every older server before the first
one with this schema starts.** On PostgreSQL an older one refuses to open the database after that. The way
back is the backup made before the update (`RESTORE.md`), without what was saved since; it is the only one
once somebody has saved in an encrypted workspace with the new release (see "Every folder change and file
version names its place"). The table itself holds nothing worth keeping.

The server can still destroy ciphertext: availability is not protected, only detection.

`GET /api/vaults/{id}/feed?after=<seq>` pages every accepted statement and version manifest in
commit order, with the tree head; it is never pruned. `GET /api/vaults/{id}/tree?after=<id>`
pages the placed items with the statements behind them. `pkg/vaultclient` (`Tree`,
`VerifyFeed`, `CheckSnapshot`, `SignTreeChange`, `OpenName`) verifies both and refuses a
dropped, reordered, replayed or forged entry. `GET /api/vaults/{id}/deletions` still lists
trashed and purged items and purged versions with their statements. `GET /api/vaults/{id}/purged?after={file}`
names the purged items alone, up to 1,000 a page (`more` says that another follows): the trash age adds nothing to the feed, so a client that reads only
the feed asks here what is really left in the trash. No vault route carries a
plaintext digest; every digest is the ciphertext's.

`GET /api/vaults/{id}/files/{file}/versions/{revision|latest}` returns ciphertext plus
its signed manifest. The native client checks its pinned signer, the exact requested
document, revision and digest, then decrypts locally.

A signed `PUT /api/vaults/{id}/files/{file}/editor` binds the current saved revision and
witness head to fresh Netflux rooms. Each member receives a separate capability encrypted
to their public recipient. A reader receives a view capability. Once a binding is
active, a new file version must cite it. A new membership head retires the prior binding
and its rooms. A client rotates with a fresh room and editor keys and imports the
latest verified Office export.

`POST /api/vaults/{id}/files/{file}/editor/session` issues a scoped bearer for up to
one minute within the current witness checkpoint. The relay sends it in Authorization to
`POST /api/vault-relay/check` before forwarding a protected operation. The check requires
the active binding, vault head and linked device. Submit exactly one room or blob ID.
Room writes require an edit session. Blob reads require an ID reserved in the signed
binding's optional `blobs` list. A blob ID belongs to one binding.

## Private staging gateway

`deploy/vault-gateway/compose.yml` builds an HTTPS gateway and runs the pinned
CryptPad data relay on an isolated internal network. Docker Engine must support isolated
bridge mode. Only the gateway has a published port, on loopback. Keep the relay as the
sole other service on its private network.

Provide the following environment values. Read-only certificate mounts must be readable
by the gateway's UID 1000.

- `KY_VAULT_RELAY_AUTHORITY` names the staging KyDrive HTTPS origin. The gateway pins
  the normal destination and extends its CA trust from `KY_VAULT_AUTHORITY_CA`.
- `KY_VAULT_GATEWAY_CERT` and `KY_VAULT_GATEWAY_KEY` name its TLS certificate and key
  files. `KY_VAULT_GATEWAY_PORT` defaults to 18960.
- `KY_VAULT_RELAY_ADMIN_KEY` names the gateway's Ed25519 private key (PEM). Make one with
  `openssl genpkey -algorithm ed25519 -out relay-admin.pem`. Set
  `KY_VAULT_RELAY_ADMIN_PUBLIC_KEY` to its raw public key,
  `openssl pkey -in relay-admin.pem -pubout -outform DER | tail -c 32 | base64`. The relay
  lists that key as its only admin, and KyDrive takes the same value as
  `KYDRIVE_VAULT_GATEWAY_KEY`.
- `KY_VAULT_RELAY_ORIGIN` and `KY_VAULT_SANDBOX_ORIGIN` configure upstream CryptPad's
  two distinct origins. `KY_VAULT_CLIENT_ORIGINS` lists up to two permitted origins,
  separated by a comma. Use HTTPS for remote origins.

From the repository root, run
`docker compose -f deploy/vault-gateway/compose.yml up -d --build` after setting these
values. This project uses its own data volumes. For the disposable acceptance use the
command below, which starts and cleans up a separate project with synthetic data and TLS
keys.

A client opens `wss://<gateway>/cryptpad_websocket?room=<registered-room>` with
subprotocols `kydrive-vault` and `grant.<KyDrive bearer>`. The gateway selects only
`kydrive-vault` and omits the bearer from upstream requests. Never log the offered
WebSocket subprotocol header or the HTTP Authorization header.

The gateway checks the connection and each forwarded WebSocket frame against KyDrive
without a lease cache. It allows room joins, leaves, messages and specific CryptPad
history operations. CryptPad's ordinary `GET_HISTORY` can create metadata and requires
an edit lease. The gateway allows `IS_NEW_CHANNEL` and `GET_METADATA` for a signed room.
A view lease can use `GET_FULL_HISTORY` or `GET_HISTORY_RANGE`. The gateway closes
connections that attempt unknown commands, direct peer messages or account RPC. A relay
heartbeat reply must match the challenge on the same connection.
The browser renews its grant against a freshly verified checkpoint every 25 seconds.
The gateway accepts renewal only for the same binding, device, principal and edit role.

The HTTPS file surface accepts authenticated GET, HEAD and single-byte-range reads at
`/blob/<first-two-hex-digits>/<48-character-blob-id>`. Reads require an active signed blob
reservation. `PUT /checkpoint/{blob}` accepts one encrypted checkpoint per signed ID
from an active editor. KyDrive reserves the byte charge before the gateway forwards the
upload, streams up to 32 MiB into its sealed blob store, and rechecks access before
publishing. Failed uploads release their reservations. The reservation expires after one
minute if the process stops. GET requires the same binding and a committed checkpoint.
KyDrive bulk snapshots include committed checkpoints. The gateway blocks upstream account,
config, datastore and
upload routes. This profile supports 32 WebSocket connections and 1 MiB text frames, with bounded
forwarding queues. It checks authorization before each HTTP request to the relay.
KyDrive allows 6,000 relay checks per source IP per minute. A shared gateway consumes
that budget for both incoming frames and each outgoing copy of a room message. Measure
authorization denials and KyDrive load alongside relay memory during capacity testing.

### Gateway acceptance

Run with Docker Compose, OpenSSL, Chrome and the installed web dependencies.

```sh
KYDRIVE_VAULT_GATEWAY_FIXTURE=1 go test -race -count=1 -v -timeout=6m \
  ./internal/api -run '^TestVaultWitnessAndRevocation$'
```

Chromium sent live room traffic through the real gateway and pinned private relay. The
test verifies a write, history replay, bound blob download and range read before
revocation. It rejects checkpoint overwrites, reader writes, foreign IDs and renewal with
a different scope. It also denies raw relay paths and unapproved history or RPC. When KyDrive returned 503, the gateway refused the operation. After witnessed
removal, open sockets closed and reconnects and direct blob reads failed. The remaining
member could join a new signed binding. An edge-network peer also failed to reach the
relay's private address directly. The test then reads the room's files on the relay and
checks that KyDrive holds exactly their size as the room's history. It retires the room as a
purge does, and waits for the gateway's next periodic sync to delete both files on the relay.

## DOCX integration fixture

Use a fresh copy of the previous pinned editor proof directory with `prepare.sh`,
`verified-front.mjs`, `browser-fixture.mjs`, `check-export.py` and the synthetic
`fixtures/edit.docx`. Run its `prepare.sh` to start the loopback CryptPad relay and
build the locally signed editor bundle. The Go test launches the browser runner and the
loopback origins. Use Chrome and the repo's installed Playwright Core.

```sh
KYDRIVE_DOCX_FIXTURE=/path/to/prepared-proof \
OFFICE_PLAYWRIGHT="$PWD/web/node_modules/playwright-core/index.mjs" \
go test -count=1 -v -timeout=5m ./internal/api -run '^TestVaultWitnessAndRevocation$'
```

The fixture uses disposable browser accounts and keys. The native fixture controller
encrypts the file and capabilities before sending them to KyDrive. It decrypts the stored
version for local editor import and verifies saved exports byte for byte. The browser runner
and controller exchange DOCX files in a private test directory. The fixture proxy checks
registered rooms with the live KyDrive relay endpoint. It lets the stock CryptPad client
bootstrap its test account and originate candidate rooms on the isolated relay.

The local DOCX run on 2026-11-27 wrote three immutable versions. It recovered both
collaborators' edits from a saved export. After membership removal the active browser
connection's write was refused. The old editor key opened zero of ten signed frames
in the new rooms. A live edit confirmed by the second browser survived restarting the
relay before a KyDrive export. The relay working set peaked at 512 MiB for this fixture.
`TestBulkRestoresVaultCiphertext` also recovered the exact saved bytes from the Restic
snapshot and decrypted them with the client key.

## Qualification status

The current signed catalogue supports manager-only membership changes and up to 64
members. Each role change rotates the vault key. The independent witness uses the persisted
KyDrive commit as its append authority.

The loopback browser integration covers DOCX, XLSX and PPTX between linked editors,
reopening a live document, manual signed exports and removal during editing. The staging
adapter reserves three checkpoint slots per document binding. It leaves CryptPad account operations,
chat, cursors and attachment insertion out of this profile. Initialize from one browser
before others join. If initialization stops after persisting its checkpoint and before
publishing its encrypted room state, restart that document in a fresh binding with a
new witnessed head. Staging uses disposable data and profiles.

Production qualification still needs the client recovery flow (the server side is
`TestVaultRecoveryKeyReplacement`) and coordinated recovery of KyDrive and CryptPad history.
Witness restore follows "Witness rollback and restore" above
(`TestWitnessRefusesRollback`, `TestWitnessCommandRestore`, `TestPinRefusesRolledBackWitness`,
`TestPinAcceptsHonestWitnessRestore`). Peak-load memory up to 20 open documents or 20 editors was
measured on one host; see the [cost measurements](superpowers/specs/2026-11-29-cryptpad-cost-measurements.md),
which also show the relay-check limit closing sockets above about 5 continuous typists per
gateway document. The adapter serves pinned assets in the local fixture. A remote
deployment needs the same patches and transport restrictions on controlled asset
origins. Consult the [vault design](superpowers/specs/2026-11-22-e2e-vault-design.md)
for the remaining protocol.

`TestVaultWitnessAndRevocation` exercises signed ciphertext storage, mismatched and stale
exports, read-only sessions, rotation, organization boundaries, competing commits and
receipt recovery after a lost response. `TestWitnessMonotonicHead` checks expiry,
independent key verification, racing extensions and rollback refusal.
