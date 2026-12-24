# KyDrive end-to-end vaults, design

Date: 2026-11-22. Status: draft for the owner's approval. Nothing here is built.

A **vault** is a workspace whose files and names are encrypted on the member's device. The
server stores, versions and syncs the ciphertext, and enforces membership and quota, but it
cannot read what is inside. Everything outside vaults is unchanged: the server keeps reading
plaintext there, so search, previews, Euro-Office and admin recovery keep working.

Owner decisions of 2026-11-22 (fixed, not reopened here):

1. Vaults exist in both modes. On the multi-tenant service they sit beside the per-org data
   keys of the tenancy spec (`2026-11-20-tenancy-design.md`, D14). The vault is what protects
   against the operator; per-org keys do not.
2. **Escrow on single-tenant installs:** the org admin may hold an escrow key that opens
   every vault on the install.
3. **No escrow on the multi-tenant service.** Only staff are administrators there (tenancy
   owner decision 4), so escrow would hand vaults to the operator. Each member has only their
   own recovery key.
   - Since 2026-11-23 every paid plan, Business included, runs on that service (tenancy owner
     decision 5). So a Business team's vaults have no escrow either.
   - Only an Enterprise install, which is single-tenant, can give its admin one.
4. Orgs cannot bring their own key.

Line references are to KyDrive `origin/master` at `efdd9a4`. "Unverified" marks a claim this
note did not check in code or by running it.

## What a vault gives up

Inside a vault, these do not work, and the server refuses them for vault items:

- content search and the search index;
- previews, thumbnails and text extraction;
- Euro-Office viewing and editing;
- WebDAV, MCP and AI agents;
- zip downloads;
- organisation links, guest links and KyPost peer access;
- server-side handover, and admin recovery other than escrow.

The web app lists a vault and its sizes, but shows no names or contents in v1. It says to
open the vault in the desktop or Android app. A web client is served by the server it would
have to protect against, so it cannot keep this promise until its code can be verified
independently of the server (Residual risks).

## Formats

Everything is an age file (`filippo.io/age` v1.3.2, `go.mod:8`), and every recipient is
age's post-quantum hybrid, ML-KEM-768 with X25519 (`HybridRecipient`, `pq.go`). The desktop
client's core is Go (`kydrive-desktop/core`), so it uses the same library. The Android app
has no age implementation today, so choosing or writing one is part of V4 (unverified:
which Kotlin implementation supports the hybrid recipient).

Signatures are hybrid too: Ed25519 and ML-DSA-65 together, and a signature counts only when
both verify. ML-DSA is Go's `crypto/mldsa`, which the Go 1.27 toolchain the repositories
build with provides. Using it moves the client module's `go` line to 1.27 (unverified:
whether that suits every client build). Android needs an ML-DSA implementation as well (V4).

| Key | Made where | Held by | Opens |
|---|---|---|---|
| User key, an age hybrid identity and a hybrid signing key per user | The user's first device that opens a vault | Each of the user's devices, in the OS keystore. The server holds a copy encrypted to the recovery key. | Vault keys wrapped to the user. The signing half signs the user's vault log records. |
| Recovery key, an age hybrid identity | The same device, shown once as text and a QR code | The user, offline | The server's copy of the user key |
| Vault key, an age hybrid identity per vault | The creating member's device | The server, as one copy wrapped to each member's user key and, on single-tenant, one wrapped to the escrow key | The vault's files and names |
| Escrow key, an age hybrid identity and a hybrid signing key per install (single-tenant only) | The org admin's device | The admin, offline | Every vault key wrapped to it. The signing half signs an escrow access record. |

- **Files.** Each file version is an age file encrypted to the vault key's recipient. The
  client uploads it through the existing upload paths as opaque bytes. The server then seals
  it at rest as it seals any blob (KYB2, `sealed.go:19-23`), under the deployment key or the
  org key, so a purge's crypto-shredding covers vault ciphertext too.
- **Names.** A name is encrypted by the client under a name key derived from the current
  generation's vault key. The row records that generation (`vault_generation` on
  `drive_files` and `drive_folders`), so a client knows which key opens each name. A rename
  re-encrypts under the current generation.

  `name_hmac` is an HMAC of the name under the vault's **name-index key**: one random key made
  at `create` and kept for the vault's life. Each generation's `drive_vault_keys` row carries it
  as `name_index`, encrypted to that generation, so every member and the escrow key can read it. One
  name has one `name_hmac` in every generation, so the live-name unique index and a
  client's exists-already lookup work across rotations. The cost is that a removed member
  who kept the name-index key can test whether a name they guess exists in the vault
  (Residual risks).

  For a vault item, the server's name sealing (`names.go:67`, `seal`) takes the client's
  ciphertext as the name and seals it again under its own name key, so the org key's
  crypto-shredding covers vault names too. It stores the client's `name_hmac` unchanged
  instead of computing one, so the live-name unique index (`names.go:19`,
  `drive_live_names`) works without plaintext. `open` returns the client's ciphertext.
- **Sizes.** Quota counts the ciphertext, which is what the server stores.

## Server changes

- **Schema** (both backends):
  - `drive_user_keys(user_id, public_key, signing_key, fingerprint, recovery_copy, created)`,
    the fingerprint covering both public keys;
  - `drive_workspaces.vault` (boolean). A vault is created by its first member's client, in
    the member's own org, and that member is its first log signer. This is an exception to
    the tenancy spec's D10 (multi-tenant shared workspaces only from suite groups): a suite
    group cannot receive a vault key, so a vault can never come from one. It does not wait
    on that spec's question 15. The org's storage pool bounds it like any workspace;
  - `vault_generation` on `drive_files` and
    `drive_folders`, the generation that sealed each name;
  - `drive_vault_keys(workspace, generation, previous, name_index, created)`: one row per vault
    key generation. `previous` is the generation before, and `name_index` the vault's
    name-index key (Formats, Names), both encrypted to this one (Key generations);
  - `drive_vault_members(workspace, user_id, generation, wrapped_key, added_by, added)`, with
    one row per member, wrapping the current generation;
  - `drive_vault_escrow(workspace, generation, wrapped_key)`, one row per vault, wrapping the
    current generation to the escrow key;
  - `drive_versions.vault_generation`, the generation a vault version was encrypted under,
    and `drive_versions.vault_upload`, the version's signed upload record (Freshness), stored
    and returned with the version;
  - `drive_vault_log(workspace, seq, record, signer, signature)`, the vault log (The vault
    log), which the server stores but cannot forge;
  - `drive_escrow_key(public_key, signing_key, fingerprint, created, created_by)`,
    single-tenant only.

  On the multi-tenant service every table is org-owned (tenancy D4).
- **Rank.** Inside a vault, a member's rank comes only from their `drive_vault_members` row.
  Group grants, shares and links never apply, because a group or a link holder cannot
  receive the vault key. Members are individual accounts.
- **Plaintext paths refuse vault items.** One check sits in each path that reads content:
  - `drive_preview.go`, thumbnails and text extraction;
  - the indexer;
  - `drive_zip.go`;
  - the WebDAV and MCP handlers;
  - editor sessions;
  - link and guest creation and opening;
  - KyPost peer paths;
  - `handover.go`;
  - name sealing (`names.go`), which stores the client's ciphertext and `name_hmac` as above.

  A source scan in the style of `TestOrgSQLNamesOrgID` fails when a new content path omits
  the check.
- **Membership.** Adding a member is a call from an existing member's client. It carries the
  vault key wrapped to the new member's public key and a signed `add` record for the vault log.
  The server checks that the caller is a member and the target is an active account (in the
  caller's org on the multi-tenant service). It cannot check that the wrap is correct. Its
  checks keep the rows consistent; the log, which clients verify, is what makes membership
  trustworthy.

  Removing a member is one `remove` record that also rotates the vault key: it carries
  everything a rotation carries (Key generations). Removal and rotation are therefore one
  commit, with one witness checkpoint, and no head ever names a removal whose newest generation
  the removed member still holds. The server deletes their row at once and stops serving
  them. Files the removed member already downloaded stay readable to them.
- **Key generations.** A rotation, alone or inside a `remove`, makes generation n+1 and
  uploads, in one call:
  - the `drive_vault_keys` row, with generation n encrypted to n+1's recipient as `previous`;
  - a wrap of n+1 for every remaining member;
  - on single-tenant, n+1's escrow wrap;
  - the signed `rotate` or `remove` record for the vault log.

  The server accepts it only when the call names generation n as the current one and
  carries a wrap for every member remaining after the record, and none for a member it
  removes. Two rotations racing then cannot both win. New
  versions record n+1.

  A member or the escrow key holds only the current generation. They reach every older one
  by walking `previous` back, so every version stays readable, whatever generation it
  records. A member added later gets the current generation and so reads the whole history.
  A removed member holds no wrap past their last generation.
- **Audit.** Vault creation, member changes, escrow registration and every escrow access are
  audited, with no names.

## The vault log

The server is an adversary here, so its checks above only stop races. Clients trust nothing
about a vault's members or keys unless the vault log says so.

- **Records.** The log is a hash-chained list of records, each signed by its author's
  signing key:
  - `create` (generation 1). It marks two things, for good:
    - whether the vault is `personal` or `shared`. A client refuses an `add` record in a
      personal vault's log unless an `escrow-access` record comes before it. That record turns
      the vault shared from there on, so its members may then add and remove others;
    - whether it is `escrowable`, which every vault on a single-tenant install is and no vault
      on the multi-tenant service is: a client refuses any `escrow-access` record in a vault
      that is not;
  - `add` (a member, with their key fingerprint);
  - `rotate` (generation n+1), and `remove` (a member, and generation n+1 in the same record);
  - on single-tenant, `escrow` (the escrow key's fingerprint) and `escrow-access` (Escrow).

  Each record names the workspace, its `seq` and the hash of the record before it.
  - A `create`, `rotate` or `remove` record also holds the new generation's public recipient,
    the hash of its whole `drive_vault_keys` row (its encrypted `previous` and `name_index`),
    the full member list with fingerprints and, on single-tenant, the escrow fingerprint.
  - A client refuses a `remove` that names no new generation, and refuses a key row, whether
    loaded normally or in a restore replay, whose hash differs from its record's.
  - Every record but `escrow-access` must be signed by a member of the vault as the log stood
    before it. In v1 every member may add, remove and rotate.
- **What a client checks** before it uses a vault:
  - it walks the log from `create`, or from the last record it trusted;
  - it verifies every signature against the keys it has pinned;
  - it checks that each signer was a member at that point.
- **What a client refuses:**
  - a record that fails any of those checks;
  - a log shorter than, or forked from, the head it stored;
  - a vault key whose public recipient differs from the one in its verified `create` or
    `rotate` record.
- **What a client does with it:**
  - It encrypts new versions only to the newest verified generation.
  - It wraps keys only to the members, and the escrow key, that the verified log names.
  - It keeps the verified head (`seq` and hash) for each vault on the device, so a server
    that rolls the log back, or shows two members two different logs, is caught.
- **What this stops.** A malicious server cannot slip in a generation it knows, add a
  member, or undo a removal, even while every pinned fingerprint stays the same. It can still
  withhold records from a device, which Freshness bounds.

### Freshness

Signatures cannot show a device that a newer record exists. A server that carries every
message can keep a whole group of members on a head another member has moved past, and those
members' own signed statements would only vouch for each other. The removed member would then
read what they upload. Only a party the server cannot control can say which head is current,
so freshness rests on an independent **witness**. It applies to every **witnessed vault**:
every vault except a personal one that is not `escrowable` (below).

- **The witness** is a checkpoint service that clients reach directly, never through the
  KyDrive server. It is operated apart from the KyDrive server, and on the hosted service
  apart from our staff (question 5).
  - It keeps, per vault log, the newest head it has seen: `seq` and hash, under an opaque log
    ID, the hash of the `create` record. It learns no names, members or contents.
  - It signs a checkpoint of that head with the time, and accepts a new head only if it
    extends the old one: `seq` higher, with the client showing the records in between. So it
    never signs a fork or a rollback.
  - The checkpoint format follows C2SP's `tlog-checkpoint` and `tlog-witness` (unverified:
    whether an existing public witness suits, or ours must be run apart).
- **Committing, server first.** A client's `add`, `remove`, `rotate` or `escrow-access`
  goes to the server first, which accepts it only as the next record of its log (the
  acceptance rules above). Only a record the server accepted is sent to the witness. So two
  racing changes are settled by the server, and the witness only ever sees one of them.
  - The change takes effect once the witness holds a checkpoint naming its head. A removal is
    effective for everyone at that checkpoint's time.
  - A record the server holds but the witness has not checkpointed, because its client
    crashed between the two steps, is sent to the witness by the next device that verifies
    it. Any device can do it, since the records carry their authors' signatures and the
    witness checks they extend its head.
  - Until then, the checkpoint names an older head than a device's own, so uploads to the
    vault block (The rule), and the device forwards the records at once.
- **The rule.** Before each upload to a witnessed vault, the client asks the witness for its
  current checkpoint. It reuses one for at most 5 minutes, for a batch of uploads (question 6).
  One dated up to 2 minutes ahead of its clock counts as current (native clients spec, §4.3).
  It encrypts only when that checkpoint names exactly the head it has verified.

  A checkpoint naming a newer head proves records are being withheld. Then, and whenever the
  witness cannot be reached, the client blocks the upload and says it cannot confirm the vault
  is up to date. There is no offline fallback, and it never falls back to the generation it
  has. The rule does not depend on what other members' devices say, so a group the server
  keeps on an old head blocks at its next upload.
- **When a removal takes effect.** At the removal's checkpoint, for every device: a device
  the server withholds it from blocks at its next upload after that, or within the 5-minute
  reuse of a checkpoint it already held.
- **Only a vault that can never gain a member skips the witness:** one whose signed `create`
  record marks it both `personal` and not `escrowable`. That is a personal vault on the
  multi-tenant service. It can never gain a member, so no device can skip the witness by
  holding an out-of-date view.
  - Every other vault uses the witness from creation, even while it has one member: every
    shared vault, and every vault on a single-tenant install, personal ones included.
  - On a single-tenant install, `escrow-access` can add the admin or a successor to a personal
    vault, which may later add and remove members as in any shared vault. Its devices already
    check the witness, so none of them depends on seeing that record before freshness
    applies.
  - The `create` record fixes both marks, so a client's decision never rests on the current
    member list or on whether it has seen a later record.
- **Upload records.** Every version carries a signed upload record, signed by the uploader.
  It holds:
  - the workspace, the file ID and the version's revision;
  - the SHA-256 digest of the version's ciphertext;
  - the head the uploader used, its generation, and the witness checkpoint it held.

  Anyone can encrypt to a vault's public recipient, the server included. So a client accepts
  a downloaded version only when its upload record verifies against a member's pinned key, the
  uploader was a member at that head, and the record's workspace, file, revision and digest
  match what it downloaded. A file the server made up, or one moved from another file or
  vault, is refused.
- **Detection.** A member who
  sees a version encrypted under a generation an earlier committed record revoked is warned
  that records were withheld, and so is the uploader once their device catches up.

### Deletion statements

Decided by lichenford on 28 November 2026. The owner may override it.

- **Why.** A client accepts a version only when a member's pinned key signed it (Upload
  records). A deletion is the same kind of claim about the vault, so it needs the same
  guarantee. Without it, the server could hide a file from members, and they couldn't tell.
- **The statement.** Trash, restore and purge are each a hybrid-signed `vault.Deletion`,
  under its own domain. It names the org, vault, file, revision (0 for the whole file, n to
  purge one older version), action, head, generation, signer and a single-use random nonce.
- **What the server checks.** The signer must be the caller, an editor or manager at the
  exact current head, with a fresh witness checkpoint, and a manager for a purge (editors
  trash and restore; destroying versions takes the manager rank, as root `AGENTS.md` requires).
  The server refuses a nonce the vault
  has seen, and a statement for another file. It stores the statement with the file's state
  or the version purge, and `GET /api/vaults/{id}/deletions` returns it.
- **The rules follow ordinary files.** A trashed file still counts against quota, takes no
  new version and can be restored. Only a trashed file can be purged. An older version can
  be purged on its own; the current one goes only with its file. A file trashed longer than
  its workspace's trash age is purged by retention. The original trash statement covers that
  purge, so retention needs no new statement.
- **What a client does.** It treats a file as deleted only with a valid statement, signed
  by someone who was an editor at the cited head (a manager, for a purge). Otherwise it shows the file as missing
  from the server.
- **What it does not protect.** The server can still destroy ciphertext. Availability is
  not protected. Only detection is: a deletion can't be made to look member-made.
- S2's signed change feed reuses the same statement type for the encrypted tree (Encrypted
  tree (S2), below).

### Automatic revisions and thinning (D7, N = 1)

Added by knot on 29 November 2026. **The owner chose option (a) on 29 November 2026.**

- **Why.** D7 sets the editor's export interval N by a cost test. The measurements
  (`2026-11-29-cryptpad-cost-measurements.md`, "Two conditions come with N = 1") recommend
  N = 1 minute. Each export is a new signed, encrypted revision that counts against quota and
  is kept until a manager purges it, so an hour of editing keeps 60 revisions.
- **The options.**
  - **(a)** The timer skips a document unchanged since its last export. Automatic revisions are
    thinned to every one from the last hour, plus the newest automatic revision of each older
    UTC day. Manual saves are never thinned. **Chosen and built.**
  - **(b)** Option (a) with a different window (`vaultclient.Thinning.Recent`).
  - **(c)** No thinning, with a larger N. Storage then grows by 60/N × the document size per
    editing hour.
- **The flag is signed.** `vault.Revision` gains `auto` and `time_ms` (the signer's clock when
  it sealed the export). Both are under the revision signature, so the server can neither forge
  nor strip them, and both are omitted when unset. A manifest from before them keeps its signed
  bytes and reads as a manual save. Manual saves carry neither field. The server stores the
  manifest as before and returns it with the version and in the feed. It adds one check: when
  an upload starts, `time_ms` must be within the checkpoint age (5 minutes) of its own clock.
  Without that check an editor could date an export into an earlier day, become that day's
  newest, and so get an older daily revision thinned. No schema change is needed.
- **Only managers thin.** Thinning is a set of member-signed version purges, signed on a
  manager's client and applied by the server as any purge (#228, DB-H1). Editors may not purge
  "automatic" revisions. The signer sets the flag, so an editor could mark its own saves
  automatic and then destroy history. `TestVaultThinningNeedsManager` checks that the purge rule
  covers automatic revisions.
- **What the client does.** The server never decides what to thin and never sees content.
  - `Tree.Versions(file)` returns the revisions verified from the feed.
  - `ThinPlan(versions, now, policy)` returns the automatic revisions to purge. It never
    returns a manual revision or the current one.
  - `Session.ThinPurges` signs one purge per planned revision, chained on the tree head. It
    refuses anything that is not an older automatic revision. On a conflict the client reads
    the feed and plans again.
  - Which manager client runs it, and how often, is client work and not yet built.
- **Skipping unchanged documents.** The export timer (willowbank's, not built) calls
  `vaultclient.ExportNeeded(last, body)` with the plaintext digest of the document's last export
  or save, and skips the export when it matches. That digest is of plaintext, so it stays on the
  device and is never sent or logged.
- **Limits.** Time is the signer's clock, bounded by the server's at upload. A server that lies
  about that check can at most get older automatic revisions thinned, and it can already destroy
  ciphertext (availability is not protected). A client that verifies the feed refuses a purge
  that no manager signed.

### Encrypted tree (S2)

Decided and built by marram on 29 November 2026, for whole-drive E2E (decisions, section 4:
the catalogue grows folders, encrypted names, a change feed and trash). The owner may
override it. Where this section and Names (Formats) differ, this section is what is built.

- **Items.** A vault holds files and folders, each with a client-chosen UUID. An item has a
  kind (`file` or `folder`), a parent folder (`""` is the vault's root), a sealed name and a
  name tag. The server stores the sealed name and the tag, never a plaintext name. A file's
  versions are the existing signed revisions. A version uploaded before its file is placed is
  accepted, as before, but no tree shows it until a `create` places the file.
- **Sealed names.** The client encrypts a name with AES-256-GCM (random 96-bit nonce) under
  HKDF-SHA256 of the current generation's vault key (`kydrive-vault-name-key-v1`). The
  associated data binds the org, vault, item and generation, so a name cannot be moved to
  another item. A reader of an older name walks `previous` back to its generation.
- **Name tags.** The tag is HMAC-SHA256 under the name-index key of
  `kydrive-vault-name-tag-v1`, the parent and the exact name. It is unique among the live
  items of a folder. Binding the parent means equal names in two folders have unrelated tags,
  so the server learns less than with a tag of the name alone. Names are exact and
  case-sensitive, as in the plaintext drive: 1 to 255 bytes of UTF-8, with no `/` or NUL,
  and not `.` or `..`.
- **Statements.** Every change to the tree is a `vault.Deletion`, the S1 statement type,
  extended. Its `kind` marks a tree statement. The actions are:
  - `create` and `move`, which carry `parent`, `name` (sealed) and `tag`. A rename is a move
    to the same parent;
  - `trash`, `restore` and `purge`, as in S1. `purge` with revision n > 0 purges one older
    version of a file.

  Each statement also carries `sequence` and `previous`, the hash (SHA-256 of its JSON) of
  the statement before it, `""` for the first. So the tree's statements form one hash chain
  per vault, signed link by link by members. An S1 statement has none of these fields, so
  its signed bytes are unchanged. The server no longer accepts one: trash, restore and purge
  now need a placed item. A file that S1 trashed or restored has an unplaced row, and a
  member's `create` places it, live, like any unplaced file. A file that S1 purged stays
  purged.
- **What the server checks.**
  - The S1 checks: the signer is the caller, an editor or manager at the exact current
    membership head (a manager for a purge), with a fresh witness checkpoint and a
    single-use nonce.
  - The statement extends the tree head: `sequence` is one more and `previous` is its hash.
    It is applied in one compare-and-swap with the membership fence, so two statements built
    on one head cannot both win. The loser reads the feed and rebuilds. Posting the head
    statement again changes nothing.
  - The tree rules:
    - A parent must be a live folder whose ancestors are all live.
    - A folder never moves into its own subtree.
    - No path holds more than 256 folders. A create or move is refused when the new
      parent's path, plus a placed folder itself and the folder levels under it, would pass
      that. Folders count whatever their state, purged ones included. The trash age purges
      without a statement, so members' trees cannot tell a purged folder from a trashed one,
      and counting every state keeps them in agreement with the server.
    - A live name is unique in its folder.
    - An item inside a trashed folder takes no version, no statement and no new child, until
      the folder is restored.
    - Restore is refused while a live sibling holds the name.
    - Purge needs the trash, and purging a folder purges its whole subtree, even items that
      were trashed on their own. The retention purge of a trashed folder does the same, under
      its trash statement.
    - A folder never takes a version.
- **The feed.** `GET /api/vaults/{id}/feed?after=` pages every accepted tree statement and
  every version's signed revision manifest in commit order, with the tree head. The cursor
  (`seq`) is the server's and is not signed. The feed is never pruned, so a new device
  verifies the whole tree from the first entry. Schema 38 backfills the versions a vault
  already holds. For each file it adds every revision in order, as its manifest or, for a
  version S1 purged, as that member-signed purge statement. Entries are ordered by the
  membership head each version cites. A client accepts such an unchained S1 purge only in its
  revision's exact place, and only from a manager. It moves neither the chain nor the heads. A
  version an editor purged under S1, before purge needed a manager, leaves that vault's feed
  unverifiable. No vault holds one, since every install starts empty (decision D14).
- **The snapshot.** `GET /api/vaults/{id}/tree?after=` pages the placed, unpurged items, each
  with the statement that placed it, the statement behind its state and its newest revision,
  with the tree head and feed cursor.
- **What a client verifies** (`pkg/vaultclient` `Tree`, `VerifyFeed`, `CheckSnapshot`):
  - each statement is signed by a member who could edit at the membership head it cites, and
    that head is one the device verified. A purge must come from a manager there;
  - membership heads never go back along the feed;
  - each statement's `sequence` and `previous` extend the tree the device has verified.
    A dropped, reordered, replayed or cross-vault statement breaks the chain, and is refused;
  - each file's versions number 1, 2, 3 … with no gap. A dropped or reordered version is
    refused. A purged version keeps its feed entry, and its purge is a statement;
  - every statement obeys the tree rules above, so one the server could not have accepted is
    refused too;
  - a snapshot equals the verified tree at the same head. It may lack a trashed item and
    anything under a trashed folder, which the trash age may have purged. It may lack no
    other item, and nothing may differ. A snapshot alone
    proves nothing: a device trusts it only against a tree it verified from the feed;
  - `OpenName` checks the tag against the name it opens, so a client that sealed one name and
    tagged another is caught.
- **Choices left open, taken so that members can detect tampering:**
  - a member-signed chain rather than a server-numbered feed. A server-numbered feed is
    simpler, and lets two members change the tree at once, but its server could drop or
    reorder entries unseen. The cost is that every tree change waits on the tree head;
  - the parent is bound into the tag, as above.
- **What it does not protect.** The tree head is not witnessed, so the feed is fork
  consistent, not fresh. A server can withhold the newest entries from a device, or show two
  devices two forks of the chain. It cannot hide this for long:
  - a device on a withheld head sees its next tree change refused, until the server shows it
    the entries;
  - a fork shows as soon as two members compare tree heads.

  Versions are not in the chain, so the newest version of a file can be withheld the same way.
  Availability is not protected, as for deletions: the server can still destroy ciphertext.
- **The plaintext digest is not on the wire.** The server never sees a vault file's plaintext,
  so it cannot compute its SHA-256. Every vault digest (`drive_vault_versions.digest`, the
  `KyDrive-Content-SHA256` an upload carries, the revision manifest) is the ciphertext's.
  `TestVaultRoutesCarryNoPlaintextDigest` checks every route a member reads.
- **Workspace and vault.** The routes are keyed by vault. A vault's quota is its workspace's
  (`drive_vaults.workspace`, S1). Pointing a workspace's own routes at its vault is client and
  later work.

### Metadata metering and compaction (added 2026-11-29, Daybreak DB-H2)

Decided by turnstone on 29 November 2026 for the metering; compaction is a question for the
owner and is not built.

- **What grows.** Membership records, editor bindings with their rooms and blob reservations,
  retired rooms, tree statements (S2's create, move, trash, restore and purge) with their
  nonces and feed entries. None is freed when its file goes:
  records and statements are the vault's history, nonces stop replays and retired rooms stop a
  room being bound twice.
- **Built now: metering** (`internal/drive/vault_meter.go`, drive schema 42). Each such write
  charges its rows and bytes to its org in the same transaction, in `drive_vault_usage`,
  against a lifetime allowance (default a million rows and 1 GiB per org), and to its signer's
  share of it (a tenth), so no one member can spend the org's allowance, even across vaults
  they create themselves. It also counts against
  its vault's hourly rate: 600 tree statements, 600 membership records and 240 editor
  bindings, each counted apart, so editors cannot spend the budget only managers' records use.
  Past either, the write is refused (`ErrQuota`, 413) and stores nothing. A revocation (a
  `remove`, or a `role` change that lowers a role) is charged but never refused: a spent
  allowance must never keep a member in. Removals are bounded by the adds before them, and
  demotions by the promotions; they are recorded apart and spend no allowance. Key maintenance
  (`rotate`, `rekey`) draws on its own allowance of the same size, so a spent ordinary
  allowance never stops a manager re-keying a vault and re-keying never spends other members'. An org's
  charges touch only its own rows, so an org at its allowance does not slow or refuse another
  (`TestVaultMeterIsPerOrg`). Rows written before schema 42 are not back-charged. Nothing is
  refunded, so the allowance is a lifetime one until compaction releases rows.
- **Compaction must preserve, at least:**
  - *The trust root and the chain a device can verify.* A device verifies records from the
    `create` record (whose hash is the log ID the witness keys on) or from the last head it
    verified. A compacted log keeps the `create` record and a tail reaching back past the
    oldest head any of the vault's active devices last verified. A device older than the tail
    cannot check the removals it missed and must re-enrol through a member, never accept a
    server-made snapshot.
  - *Witness freshness.* The witness only accepts a head that extends its own, with the
    records in between. Compaction never removes records the witness has not checkpointed, and
    a checkpoint of the compacted head must still verify against the witness's log ID.
  - *Key history.* Rotation records carry the previous generation's key wrapped to the new one
    (`State.Previous`). They stay for as long as any version, checkpoint or room history
    encrypted under an older generation exists.
  - *Replay protection.* A tree statement must cite the exact current membership head and
    extend the tree head by one, so the chain already refuses a replay; the nonce is a second
    guard. Compacting nonces is therefore safe for every statement below the tree head, but
    compacting the feed is not: clients verify the tree from the feed (S2), so a compacted feed
    needs a member-signed checkpoint of the tree state that devices accept in place of the
    entries it replaces, with the same rule as the log for devices older than it.
  - *Room tombstones.* A retired room must never be bound again while the relay still holds its
    history or any grant for it can be live. Tombstones can be partitioned by retirement month
    and dropped only once the relay has deleted the room (9A's `REMOVE_DOCUMENT`) and the
    longest grant has expired.
  - *Statements behind state.* The statement stored with a file's state, or with a version
    purge, is what lets members verify it was member-made. It goes only with that state row.

### After a capsule restore

A restore brings `drive_vault_log` back to the snapshot. Devices that saw later records then
find a log shorter than their stored head, which they would otherwise refuse as a rollback.

- **Replaying.** A device's client keeps the verified records, and the `drive_vault_keys` rows
  of every generation it has seen, not just the head. When the server's log is a prefix of its
  own, the client replays in one call:
  - its later records;
  - the `drive_vault_keys` row of every later generation, each with its `previous` and
    `name_index`, whose hash is in that generation's `rotate` or `remove` record;
  - a wrap of the newest generation for every member those records name, and on single-tenant
    its escrow wrap.

  The server accepts a replay only for a vault marked restored. It checks that the records
  extend its log in order, that each is signed by a member as the log stood before it, and
  that each key row matches its record's hash. The normal rotation check (current generation
  named, a wrap per member) does not apply to replayed records. Every other device then
  verifies the longer log as usual, and walks `previous` back from the newest generation to
  every older one. A `remove` written after the snapshot is restored this way,
  so a removed member stays removed.
- **Until a member replays,** the vault is read-only on every device that is ahead of the
  server. If no device holds the later records, the vault stays read-only, showing which
  head is missing. There is no re-baseline: accepting a shorter log is exactly what a
  rollback attack needs.
- The restore reset (`ResetAfterRestore`) marks every vault as restored, so clients ask to
  replay instead of reporting an attack. Files uploaded after the snapshot are lost with the
  rest of the restore.

## Devices and recovery

- **A new device** gets the user key in one of two ways:
  - from a linked device, by a QR code that carries a one-time key, with only ciphertext
    passing through the server;
  - from the server's recovery copy, opened with the recovery key.
- **Losing every device and the recovery key loses the user's vault access.** On the
  multi-tenant service it loses the vault itself, unless another member holds it. The client
  says so, in those words, when the vault is created.
- **Recovery-key rotation** re-encrypts the server's recovery copy from a linked device.

### Recovery key (added 2026-11-28, built in `pkg/vaultclient` and `internal/vault`)

The spec left the format open. This is the smallest construction from the primitives above.

- **Form.** The recovery key is one age ML-KEM-768 + X25519 identity. Its age text
  (`AGE-SECRET-KEY-PQ-1…`, bech32 with a checksum, upper case, so QR alphanumeric mode) is what
  the client shows once. The recovery signing key, an Ed25519 + ML-DSA-65 `hybridsig` key, is
  HKDF-SHA256 of that text (`kydrive-vault-recovery-signing-v1`, 64 bytes split into the two
  seeds). So the text alone is the whole key. Parsing ignores spaces, line breaks and case.
- **Copy.** The account key's secrets, encrypted to the recovery recipient as an age file.
  The server accepts only an age file with one hybrid stanza and keeps only the newest copy.
- **Chain.** Each account has a hash-chained list of recovery records. Each names the
  account key and recovery public key after it and the copy's digest. Each is signed by that
  account key and that recovery key, separately domain-separated, to prove possession:
  - `register` (sequence 1): the enrolled key;
  - `replace`: a new account key, also signed by the previous recovery key (the authority);
  - `rotate`: the same account key, a new recovery key, also signed by the previous one.
    Rotation therefore needs the old recovery key: a thief of one unlocked device cannot
    take over recovery. A user who lost the recovery key but kept a device cannot rotate it
    (Residual risks).
- **Members re-adding (12C).** A `rekey` vault-log record re-adds one member under a new
  fingerprint and rotates the vault key, since the old account key may be in a thief's hands.
  A manager's client accepts the new key only from the member's recovery chain, verified from
  the fingerprint the log already pins. A member re-keys their own personal vault the same
  way, opening the old wrap with the key recovered from the copy and signing with the new one.
  The server refuses any record signed by a key the log does not pin for its signer, so after
  a replacement the old key signs nothing.
  Every client accepts a `rekey`, whoever signed it, only when the target's recovery chain
  moves the pinned fingerprint to the new one. Otherwise a server that enrolled its own key for
  a member could forge that member's self-rekey.

### Recovery chain size (DB-M2, added 2026-11-29)

**Owner decision pending (A, B, C or D).** Option C is built as the default under the
29 Nov overnight rule. Option A replaces it once the D7 witnessed key-transparency log exists.

Until schema 40 an account's chain ended for good at record 256: every later rotation or
replacement was refused. A client checks every record it is given, and needs every account
key a vault ever pinned, so the chain cannot simply be cut short.

- **A. Witnessed checkpoint (after D7).** The independent witness verifies each transition and
  signs a checkpoint of the head and every past account key. The server cannot forge it.
  Members then trust the witness for authorisation in the compacted range, not just freshness.
- **B. Era compaction.** Keep the records that start or end an account-key era, drop rotations
  inside closed eras. Inside a closed era a client can no longer check that each rotation was
  authorised by the previous recovery key.
- **C. A larger, byte-bounded chain; members read from their pin's era (built).** Nothing is
  compacted and there is no new signer, so a member verifies exactly what it verified before.
- **D. A checkpoint signed by the account's current keys.** The server can forge it by making
  up both keys, so it is ruled out.

**The cap.** A stored rotation or replacement measured 23,240 bytes and a registration about
18,700: three or two hybrid signatures and two hybrid public keys, base64 in JSON.
`MaxRecoveryChainBytes` is 91 MiB, which holds 4,105 rotations. Each row keeps the chain's
running total (`chain_bytes`), so the check reads only the head. A commit that would pass the
cap is refused with 409, as before. The limit is still permanent, but far away. Commits are
limited to 10 an hour per account, so filling the chain on purpose takes over two weeks of
nonstop rotation; rotating once a day would take over ten years. One account's rows stay under
91 MiB, and a page of 256 records is at most about 6 MB, the most one read returned before.

**Era-scoped reads.** `GET /api/vault-recovery/{user}/records` returns pages of at most 256
records with `"more": true` when another follows. `?key=<fingerprint>` starts at the first record
holding that account key, the era a member's pin is in. `?after=<sequence>` continues. Schema 40
stores each row's key fingerprint and indexes it. A manager verifying a replacement reads from
the pinned key's era; a vault history reads each member's chain from the era of the first key
the log pins for them. Neither downloads the chain before that era.

**Why the shorter read skips no check.** `VerifyRecoveryChain` and the history check now accept
a chain whose first record is a registration or a record signed by its own account and
recovery keys (`vault.VerifyRecoveryStart`). Every later link is checked in full, previous hash,
sequence and the previous recovery key's authority, and the pin must be one of the chain's keys.
A record holding the pinned key carries that key's signature, so the server cannot start the
read at a record of its own making and hand authority to its own recovery key. Nor can it drop
or alter a link after the start. The records before the pin's era decided nothing a client
relied on: someone holding the pinned account key could already present a chain starting at a
registration of that key. Removing that dependence on the pinned key itself needs A (D7).
Tests: `TestEraScopedRecoveryChain`, `TestRecoveryChainPastTheOldLimit`.

The server can still withhold a chain's newest records, as before; a client sees an older head.

## Escrow (single-tenant only)

- The org admin generates the escrow key in the desktop app. The private key is exported
  once (file, text and QR code) and never sent to the server. Only the public key is
  uploaded, after step-up, and its fingerprint is shown to the admin and in every client.
- While an escrow key exists, clients also wrap every vault key generation to it. The server
  refuses a new vault or rotation that carries no escrow wrap for the new generation. It can check that the wrap is present,
  not that it is correct (Residual risks).
- A vault made before the escrow key gets its escrow wrap of the current generation the
  next time a member's client opens it. The admin screen lists the vaults with no
  `drive_vault_escrow` row, or one behind the current generation.
- **Using escrow.** It takes two server events, and both are audited:
  1. After step-up, the admin calls the vault's escrow-access route. The server returns the
     escrow wrap and the vault log, and records the call as the escrow access.
  2. The admin's desktop app opens the vault key locally, and then appends an
     `escrow-access` record signed by the escrow key. That record adds the admin, or a
     successor for a leaver's vault, as a member, wrapping the vault key to them.

  From then on that person reads through the ordinary member routes. A non-member, admin or
  not, has no route to a vault's ciphertext. The record is in the log, so every member's
  client shows that escrow was used and by whom. The server cannot see the local unwrap
  itself; the route call and the record are what it audits.
- The multi-tenant service refuses to register an escrow key.

## Key authenticity

The server hands out members' public keys and the escrow key, so a malicious server could
substitute its own and receive the next vault key wrapped to it. In v1:

- Clients pin each public key the first time they see it, and warn loudly when it changes.
- Each member's fingerprint can be compared in person or over another channel, the way
  messaging apps show safety numbers.
- The escrow fingerprint is pinned at first sight and shown in every client.

Pinning covers the members' keys, and the vault log (above) covers everything signed with
them. A server can still substitute a key the first time a client sees it.

Key transparency (a signed, append-only log of public keys) is a later step, not v1.

## Threat model

| Attacker | Goal | Defence |
|---|---|---|
| Operator, staff, or anyone with the database, the storage and the deployment key | Read vault files or names | Only ciphertext and wrapped keys are on the server. No escrow on the multi-tenant service. |
| The same, serving altered web code | Steal keys through the browser | The web app never handles vault keys or contents in v1. |
| A malicious server at the moment a member is added | Get the vault key | Pinned keys, change warnings and fingerprint comparison. Residual for members who never compare. |
| A malicious server | Hand clients a vault key it knows, add a member, or undo a removal | The vault log: clients use only generations and members from records signed by a member as the log stood before, and refuse rollback and forks. In every witnessed vault (all but a multi-tenant personal one), an upload also needs a fresh witness checkpoint naming the client's head (Freshness). |
| A removed member | Read new versions | Their row is deleted at once, and the vault key moves to a new generation they hold no wrap for (Key generations). They keep what they downloaded. |
| A member's modified client | Leave escrow out | The server checks that an escrow wrap is present, not that it opens. Residual. |
| Holder of the escrow key (single-tenant) | Read every vault | Intended: the org admin's recovery. Every use is audited and shown to members. |
| Thief of one unlocked device | Read the vaults that device opens | The OS keystore, and device revocation, which deletes the device's access. Residual while it is unlocked. |

## Residual risks

- **Metadata stays visible:** sizes, counts, times, folder structure, membership and access
  patterns.
- **First-contact key substitution** by a malicious server, for members who never compare
  fingerprints.
- **No web access** to vault contents in v1.
- **Lost keys mean lost data** on the multi-tenant service. There is no one to recover it.
- **Escrow is honest-client only.** A modified client can create a vault the escrow key
  cannot open.
- **Old versions stay readable to a removed member** if they downloaded them.
- **A removed member keeps the name-index key,** so they can test whether a name they guess exists in the vault, though not read names written after their removal.
- **A checkpoint is reused for up to 5 minutes** (Freshness). A removal committed in that time reaches a device that already holds a checkpoint only at its next fetch, so a batch of uploads in those minutes can be readable to the removed member.
- **Witnessed vaults depend on the witness:** every shared vault, and on a single-tenant install every vault, personal ones included. While the witness cannot be reached, uploads to them block, and adding or removing members waits. Reading still works.
- **The witness learns each vault log's activity:** when heads move, under an opaque ID.
- **A lost recovery key cannot be replaced from a device.** Rotation needs the old recovery
  key, so a user who keeps a device but loses the recovery key has no recovery until the
  owner decides how a device alone may re-register one (2026-11-28 Recovery key).
- **The server can withhold a recovery chain** or a copy. It cannot forge a replacement
  without the pinned account key (Recovery chain size).
- **A recovery chain still ends** at `MaxRecoveryChainBytes`, about 4,100 records, until the
  owner chooses between A, B, C and D (DB-M2).
- **The vault tree is fork consistent, not fresh** (Encrypted tree (S2)). A server can keep a
  device on an older tree, or two devices on two forks, until the device's next tree change or
  a comparison of tree heads. Witnessing the tree head, as membership is, would close this.
- **Tree changes are serial.** Each statement must extend the tree head, so two members
  changing one vault at once retry.

## Build plan

Each PR is shippable on its own, with vaults off until V3.

1. **V1. This spec, then an outside review of the protocol** (owner's choice of reviewer)
   before any code.
2. **V2. Server and witness:** the witness service (checkpoints, extension check, its own
   deployment), and on the server the schema, including `vault_upload` stored and returned with
   each version, membership and rotation API, the plaintext-path refusals and their
   source scan, quota on ciphertext, audit. Tests:
   - every refused path, membership checks across orgs, and a vault whose items never reach
     the index or a preview;
   - a rotation refused when it names a stale generation or misses the wrap of a member
     remaining after it, and a `remove` refused when it carries a wrap for the member it
     removes;
   - after two rotations, a member added afterwards and the escrow key both open the first
     version (in the client tests, V3);
   - in the client protocol tests (V3), with every member fingerprint unchanged:
     - a server-supplied generation that no member signed;
     - a server-added member;
     - a rolled-back log;
     - a log forked between two members;
     - a committed `remove` the server withholds from a group of devices that
       keep signing statements for the old head: each blocks at its next upload, and is warned
       when the records arrive;
     - a device holding a 1-hour-old checkpoint for the old head, with the witness reachable
       and the removal checkpointed: its upload blocks at once;
     - a shared vault that went from one member to two, then had the second removed and the
       key rotated, all withheld from one device of the first member: that device still asks
       the witness and blocks;
     - an `add` record in a personal vault's log with no `escrow-access` before it, which is
       refused, and an `escrow-access` record in a vault not marked `escrowable`, which is
       refused;
     - on a single-tenant install, a personal vault where escrow added a member who then
       added and removed another, with all of it withheld from one device of the original
       member still holding the personal head: that device asks the witness before its next
       upload and blocks;
     - a downloaded version whose ciphertext digest, or file or revision, differs from its
       signed upload record, which is refused, as is one with no valid upload record;
     - a witness that cannot be reached, which blocks uploads to every witnessed vault: a
       shared vault, and a single-tenant personal vault; a multi-tenant personal vault still
       uploads;
     - a witness asked to sign a head that does not extend its last one, which refuses;
     - two racing `remove` records: the server takes one, the witness checkpoints only that
       one, and the losing client rebuilds on the new head;
     - a client that crashes after the server accepted its record and before the witness
       checkpointed it: the next device that verifies the record forwards it, and uploads
       block until it does;
     - a `remove` with no new generation, which is refused, so an interrupted removal leaves
       the old head, and its generation, in force until the whole `remove` commits;
     - a recovered device given a changed `name_index` while the signed log and generation
       recipient are unchanged, which refuses the key row.

     Each is refused before any content is encrypted to it.
   - a restore to before a `remove`, after which a member's device replays the record and its
     key row, the removed member stays removed, and every member and the escrow key still
     open the oldest version;
   - a restore to before a `remove` when no device holds the later records: the vault stays
     read-only;
   - a name written before a rotation and the same name checked after it: one `name_hmac`, so
     the duplicate is refused;
3. **V3. Desktop app:** user and recovery keys, vault create, sync, membership, rotation and
   fingerprint pinning, in `kydrive-desktop/core`. Vaults are turned on here, desktop only.
4. **V4. Android:** the same, after the age library choice.
5. **V5. Escrow** for single-tenant installs: generation, the presence check, back-filling
   older vaults, admin open and member add, audit.
6. **V6. Web:** vault listing and the "open in the app" screen.

There is no KyDrive iOS app today (the organisation's repositories have none), so iOS waits
for one.

## Questions for the owner

1. **Who may create vaults?** Recommendation: any member, with a server setting an admin can
   turn off on a single-tenant install.
2. **Shared vaults in v1, or personal only?** Recommendation: both. Members are individual
   accounts only.
3. **Fingerprint comparison when adding a member: required or offered?** Recommendation:
   offered, with a loud warning when a pinned key changes. Required comparison is safer, but
   most households would skip vaults.
4. **The outside protocol review before V2.** Recommendation: yes, for the key formats and the
   device-linking flow.

5. **Who runs the witness (Freshness)?** Recommendation: a small witness service of our own,
   deployed on infrastructure and accounts separate from KyDrive's, with its signing key held
   by someone other than KyDrive's operators. An existing public C2SP witness may serve instead
   (unverified). Without an independent witness, witnessed vaults cannot promise timely
   revocation, and the spec would have to say so.
6. **How long a client may reuse a witness checkpoint.** Recommendation: 5 minutes, with no
   offline fallback. Longer reuse means fewer witness requests on a busy sync, but a longer gap
   after a removal.
