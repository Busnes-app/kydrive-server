# Restore KyDrive

A complete restore requires a sealed KyDrive `.kycap`, its independent Restic repository and k custodian cards. Metadata alone is insufficient. Do not start the restored drive until every referenced blob has been verified.

**Before you begin, ask everybody to choose Pause in KyDrive on every linked computer.** Quitting the app is not enough: syncing goes on in the background. A paused computer stays paused after a restart. What to do with it afterwards is under "Linked computers after a restore" below.

1. Stop the destination drive. Preserve its previous data directory and image digest for rollback. Choose an empty, private restore directory.
2. Download the selected capsule through a KyRecovery operator session. Compare its ID/timestamp/digest with KyRecovery's record and the product's saved receipt; the product token cannot list or download capsules.
3. Run the product restore command. Pass only the paths and expected service name in arguments; enter k custodian shares on stdin when prompted. Do not put shares in arguments, files, shell history or environment variables.

   ```sh
   kydrive-server restore -capsule /private/KyDrive.kycap -to /private/opened -service KyDrive
   ```

   Restore automatically invalidates every restored browser session and MFA challenge, DAV and AI-agent password, desktop device/link code, service credential, organisation/guest link and leftover editor row, and discards unfinished uploads. User accounts, file ownership, group membership, direct shares and file versions remain. Users sign in and recreate the access credentials and links they need. Scheduled KyRecovery deposits are turned off, so a copy started to check a backup never deposits over the history of the server still in service; once this server is the one in service, turn them back on in Backup & recovery.

   Every link is gone. A device that asks gets the ordinary "sign in again" and keeps its files, with one exception: what was final when the backup was made is still told, so a device still erases its files if its removal with erasing was confirmed before the backup, or if its account or organization was deleted for good before it. Devices removed since the backup, and those of accounts that were only disabled, have to be linked and removed again. That is not possible for a lost or stolen one: an erasure that was confirmed after the backup is lost, so whoever removed such a device since then must treat its copies as still being there.

   If extraction succeeds but the access reset fails, the command exits with an error: keep the server stopped and repair the reported cause, then run `kydrive-server restore-reset -to /private/opened`. This command can be repeated and never generates a replacement deployment key or a missing database. Restore targets containing `?` or `#` are refused because SQLite interprets them as URI delimiters.

   The library checks the service name before combining shares and verifies capsule integrity/key binding before extracting. `opened/data/ky_server.db` is the consistent database; a database over 64 MiB is sealed as ordered parts (`ky_server.db.000-of-NNN`, ...) that restore reassembles into it and removes, refusing a capsule with a part missing; a large bulk manifest (`drive-bulk.json.000-of-NNN`) is reassembled the same way, by restore and by `bulk-restore`. `restore-reset` does the same if it finds parts. `encryption.key` restores the deployment encryption key, `identity.key` (capsules from this release on) the TLS pin identity key linked apps verify, and `recovery.pub` restores the public key pin when present. Protect the opened directory: it also contains `config/integrations.json` with OIDC, SCIM, session and editor secrets.

4. Restore the exact bulk snapshot named in the verified capsule. The destination `blobs` directory must not exist. Missing blobs, wrong keys, hash differences and an incomplete database/manifest binding fail the command.

   ```sh
   kydrive-server bulk-restore -opened /private/opened -to /new-drive/data/blobs
   ```

   Without `-repo`, the command uses the repository and credentials the capsule sealed in `config/integrations.json` (`KYDRIVE_BULK_BACKUP_REPOSITORY`, `KYDRIVE_BULK_BACKUP_CREDENTIALS`), checked as a credentials file is: an offsite `s3:https://` or `rest:https://` repository needs only network access from the new host. Pass `-repo /path` to read a copy elsewhere, such as a local mirror of the offsite repository; `-repo` uses no credentials. Capsules sealed before they carried the repository require `-repo`.

   The Restic password is derived from the capsule's deployment key (`kydrive:restic`); a repository from before that derivation still opens with the raw key, and `bulk-restore` tries both without changing the repository's keys. The next backup moves it to the derived password.

   If the capsule contains no `data/drive-bulk.json`, verify that its database has no `drive_versions` rows; an empty drive has no bulk snapshot to restore. Never silently accept a missing manifest for a database with files.

5. Copy `opened/data/ky_server.db`, `encryption.key` and (when present) `identity.key` and `recovery.pub` into the new drive data directory (`identity.key` to `KYDRIVE_IDENTITY_KEY_FILE` instead when that is set), mode 0600 and owned by the runtime UID/GID. Blobs and file and folder names are encrypted under that key; a missing or different key leaves every file and name unreadable; supplying it as `KY_ENCRYPTION_KEY` from a secret instead of the file keeps it out of the data directory (README, Encryption at rest). Preserve `config/integrations.json` securely; reconstruct runtime configuration from it, keeping the original session/SCIM/client secrets. Set database driver `sqlite`, the new persistent paths and the independent bulk mount. Change origins only deliberately and update the OIDC callback registration together. A deployment configured through `apply-setup` also reads, at every start, the credential files its stored installer configuration names; the capsule holds their values, not the files. List them with `sqlite3 opened/data/ky_server.db "SELECT value FROM server_settings WHERE key='installer.config'"` (`clientSecretFile`, `scimTokenFile`), then recreate each at that path with the value from `config/integrations.json` (`KY_KYSIGNON_SECRET`, `KY_SCIM_TOKEN`), mode 0600, owned by the runtime UID/GID. Without them the server stops with `Installer configuration refused`. If one of those values is empty (capsules from CLI `deposit` or `export-capsule` before installer configuration was applied there did not carry installer-supplied secrets), replace only that credential: issue a new KyDrive client secret in KyIdentity, or a new SCIM token in KyIdentity's provisioning settings for KyDrive. A new SCIM token must also be the runtime `KY_SCIM_TOKEN`: the server refuses to start unless the file and the variable hold the same token.
6. Restore or relocate the retained local capsules. The key pin and sealed KyRecovery token live in the restored files/database. Do not pair to another key to work around a failed pin. Unpairing deletes only URL/token and requires a separate KyRecovery administrator to revoke the old token.
7. Before exposing the restored server, reconcile accounts and permissions with current KyIdentity state: removals and changes after the backup are absent from its snapshot. Reapply local password changes made since the backup, using the existing operator reset procedure if the old audit record is unavailable; preserved password hashes are not evidence that a credential remains trusted. Restore does not rotate encryption or integration keys.
8. Start the same tested image digest. Verify workspace permissions, quotas, versions and trash; download files and open a whiteboard. Then run `backup-drill` or the Recovery screen's drill; it restores the whole bulk snapshot into `KY_DRILL_DIR` (default `<data dir>/drill`) and refuses to start without the snapshot's size plus 10% and 64 MiB free there, so point it at a scratch volume when the data volume is tight. `bulk-restore` applies the same check to its destination. Do not mark the service recovered unless both metadata and bulk checks pass.

For an upgrade, stop the only writer, take a successful complete backup, retain the previous image, then start the new image against the persistent mounts. For rollback, restore the matched database/blob checkpoint and its integration secrets together; do not assume an older binary understands a newer schema. This package has no HA or destructive migrations.

Retain every Restic snapshot referenced by a retained capsule. Bulk pruning is opt-in, off by default, never forgets the newest KY_BACKUP_KEEP deposit snapshots. KyRecovery-held capsules older than the policy may name forgotten snapshots: set the policy to outlive KyRecovery's retention. An append-only rest-server or Object Lock repository refuses prune by design; prune it from a trusted machine with credentials that may delete, never from the drive host. With pruning off, purged and retention-expired files remain in older snapshots until those snapshots are retired. The same holds for a purged shared workspace: a full restore from a capsule taken before its purge brings it back, live if the capsule predates its deletion or under Workspaces > Deleted workspaces otherwise; there is no per-workspace restore. A capsule naming a forgotten snapshot fails the bulk restore; restore from a newer capsule. Backup retention, independent destination and recovery objectives must be chosen for the actual deployment; the local fixture establishes mechanics, not a representative production restore-time objective.

Replica groundwork: restore reset also deletes the private `replica_config_fingerprint`
row. A future multi-mode startup records its effective configuration afresh.

## Linked computers after a restore

A computer may hold newer files than the restored server. Link it anew instead of letting it go on
from where it was, so that these files are kept. For each linked computer, tell the person who uses it:

1. Choose **Pause**, if you haven't yet. In KyDrive 0.7.3 do this for every account. If KyDrive already
   shows **Sign in again**, don't choose it.
2. Copy the whole KyDrive folder to another place.
3. Choose **Unlink…**. Leave "Also remove KyDrive files from this computer" unticked, then choose
   **Unlink**.
4. Once the restored server is in service, link the computer again with **Link** (0.7.3, for a further
   account: **Add account**) and choose the workspaces. If KyDrive shows **Resume**, choose it.
5. The files from before stay in their old folder. KyDrive starts a new one beside it, such as
   `Photos (2)`. Compare the two, and copy what the server doesn't have into the new folder.

KyDrive 0.6.0 and older have no **Sign in again** button. The steps are the same.

A computer that was off during the restore needs the same steps. After step 3 of the restore above it can't
sync until it is linked again. A raw copy of the data volume or a snapshot of the virtual machine has
no such step: put back that way, the server still knows its linked computers, and each one that isn't
paused syncs as soon as it reaches the server. Then keep computers that nobody could pause off the
network until they are unlinked.

## Vaults and documents after a restore

The restore reset also marks every vault restored. Members can still read a restored vault (not on
a hosted server: "Restoring a hosted database in place" below),
but it takes no new version, upload, deletion, membership change or editing session until a
member's device replays the vault records written after the snapshot
(`docs/VAULT-INTEGRATION.md`, "After a capsule restore"). A removal made after the snapshot is
restored this way, so a removed member stays removed. The restored groups may still list them, or
with a higher role: the web app then gives nobody their access back by itself. It names them to a
manager, who corrects the group or lets them in again.

Tell the people who use the drive:

- Every browser must be linked to its account again. The web app asks for the browser's
  encryption passphrase and does it (KyIdentity accounts with a keyring: by itself). The browser
  keeps its key. If the key was made after the snapshot, the server gets the same one back, and
  the person saves a new recovery key.
- If somebody made or replaced their key after the snapshot and their account was deleted since, a
  browser that opened the workspace after that gives their public key back at its next opening.
  Until then, nobody can open the workspace in a browser that never opened it before.
- If a workspace's members changed after the snapshot, someone who opened the workspace after the
  last of those changes must open it once more, in the same browser. The web app keeps the list of
  members it saw (since the release that added this) and gives it back. Until then the workspace
  does not open in browsers that hold less.
- Then a manager must open the workspace once, so that files can be saved again.

If no device holds the later records, a workspace whose members changed stays closed in the web
app. If files changed after the snapshot, a manager accepts the restored copy
(`docs/VAULT-INTEGRATION.md`). A workspace with no manager left can still be read
after a restore, but nothing can be saved in it: there is no way yet to finish the restore without
a manager. Copy its files to another workspace.

Only exported revisions are backed up (decision 7B). A restore returns each document to its
last export. **Edits made after a document's last export are lost**, and so are files
uploaded after the snapshot. Live CryptPad history is not part of the backup.

## Restoring a multi-tenant PostgreSQL deployment

A multi-tenant deposit snapshots PostgreSQL from one read-only transaction into the usual
`data/ky_server.db` member, recording its tenancy and staff org, so steps 1 to 3 and the
drill are as above.

Its blobs are not copied through Restic. They stay in the cell's bucket, under each org's
`cells/<home>/orgs/<org>/blobs/` prefix, and the capsule's `data/drive-bulk.json` (version 3)
pins the S3 version of every blob the database references. The deposit refuses a bucket
without versioning (it probes with one object under `<app>/versioning-probe/`, since the hosted
key may not read the bucket's versioning setting), and a referenced blob that has no current version or the wrong size.
Keep noncurrent versions (the bucket's lifecycle rule) at least as long as you keep capsules.
An org purge hides that org's blobs behind delete markers, and the lifecycle expires them 32
days later. The purge also destroys the org key, and the next poll that reports the org
deleted purges a restored copy again.

Instead of step 4, run `bulk-restore -opened /private/opened` with the cell's `KY_CELLS`,
`KY_DB_DRIVER=postgres` and `KYDRIVE_S3_*` settings, and `KY_RESTORE_LEDGER_DSN` naming the
cell's live KyDrive PostgreSQL primary (read only; a standby is refused, since it can lag);
it needs no local deployment. It refuses without that database, which is the erasure ledger,
and refuses one that does not know every org of the capsule. It then takes the cell's erasure
fence there, a two-hour lease it renews as it works: until the import below finishes, the live
cell records and carries out no member erasure. It closes an erased account at once, but leaves
the erasure with KyIdentity. An org deleted meanwhile is blocked at once on the live cell; only
its purge waits, and bulk-restore leaves it out (rerun it if the import reports a changed
ledger). The restored cell reads KyIdentity's erasures and orgs again from the start and serves
no customer org until it has replayed them all (it logs its progress, and alerts after 30
minutes). A hosted build runs bulk-restore only with
`KYDRIVE_HOSTED_BULK_RESTORE=on`; it is off by default until hosted restore is qualified. If the lease lapses (a stalled restore, or more than two hours
between bulk-restore and the import), the restore aborts: it hides every copy it made, and the
opened directory can no longer be restored or imported. Open the capsule again. It reads the ledger again
before each copy and just before each repoint commits, so an erasure that lands while it runs
is applied at once: nothing erased is written after that, and a copy already made for erased
data is hidden before the command finishes. Before it writes anything, bulk-restore
applies the ledger to the opened database, so a capsule taken before an erasure never brings
the erased data back. An org the ledger reports deleted is marked deleted and none of its
blobs is restored. Each member erased since the capsule is erased in the opened database as
on the live cell; if one cannot be (their org is not active there), the restore is refused.
Only one bulk-restore runs per opened directory at a time. It checks every pin it still
needs against the database before it writes. It never writes a
name the drive already uses. For each blob it decrypts the pinned version under the org key
in the opened database and seals it again under a fresh name; a sealed blob opens only under
the name it was written for. It checks the plaintext's digest and size against the manifest.
Then, in one write-locked transaction, it repoints exactly the database rows that referenced
the old name before the copy, all in the blob's org, but only if that set of rows is
unchanged.
Otherwise it hides the new object and reports the blob as skipped; the command fails, listing
the skipped blobs. Whatever happened to an old name meanwhile (a new write, a delete) is left
alone. It needs only `s3:GetObjectVersion`, `s3:PutObject` and `s3:DeleteObject`, so it works
with the hosted key. `data/drive-bulk-restore.json` in the opened directory records each
finished blob, so a rerun after a failure skips it. Run it before `migrate-postgres` imports
the opened database below. Every object it writes is recorded in the opened database before it
is sent and cleared only in the transaction that repoints the database to it, so even a crash
between the write and the repoint leaves it recorded for the next run to hide; a copy that failed, timed out or is not
wanted stays recorded, and the restore hides it and confirms it is no longer current before it
reports success. If it cannot, the command fails: rerun it before importing. The records go
with the import, and the cell rechecks them for 32 days. It refuses a pinned version that is gone. The drill writes nothing. It
checks that every pinned version exists at its size, then reads the smallest one back whole
and checks its length (and its MD5, for a single-part upload). It does not decrypt blobs. `restore` and `restore-reset` keep that tenancy. Instead of step 5's
SQLite switch, copy the opened database into an empty PostgreSQL database with
`migrate-postgres` (DEPLOYMENT.md, "Moving to PostgreSQL"), run from the opened directory's
settings: `KY_DB_DRIVER=sqlite`, `KY_DATA_DIR=/private/opened/data`, with the same
`KY_RESTORE_LEDGER_DSN`. For a bulk-restored directory it renews the fence, refuses if the
erasure ledger changed since bulk-restore finished, and after the import marks the live
database superseded: it never records or carries out an erasure again, serves no org at all
and refuses to start. A live database whose fence is malformed also refuses to start, and
its error says how to tell a superseded database from one that is not; a running one serves no
org while its fence is malformed. A fence the database could not read asks to try again. It creates the
multi-tenant schema the snapshot records, copies and verifies every row, and keeps change
sequence numbers. Single-tenant PostgreSQL still has no KyDrive backup, and multi-mode
startup stays refused. There is no per-org restore: a restore rewinds every org in the cell.

The restore reset drops every org's storage grant, so no org adds bytes until KyIdentity
grants again. The restored report sequences are older than the ones KyIdentity holds, so it
answers the next reports `stale`; KyDrive keeps no grant for those orgs and stops reporting
them (logged `ALERT storage pool`). Never change a sequence by hand: list them with
`kydrive-server storage-seq` (org, KyDrive's sequence, KyIdentity's), then run
`kydrive-server storage-seq -org <org ID> -past <KyIdentity's sequence>` for each. The next
report applies, and the org writes again once it is answered. To do it for every org at once,
stop every KyDrive server and run `kydrive-server storage-seq -all`: each org's next report counts
from the current time in milliseconds, which is past any number KyIdentity holds, and orgs that
were already answered `stale` are reported again. It writes one line to the platform log. With `-all`
the command waits until nobody else is connected to the database, and refuses if the database's clock
is more than 5 seconds away from this computer's.

The restore reset clears the bulk suite-group cursor and staged memberships, and on a multi-tenant
database who is in which group: that is as old as the backup, and somebody taken out of a group since
must not reach its workspace again. The groups and their workspaces stay. On a self-hosted server let
the elected worker scan KyIdentity's group feed from `since=0` through its tail before exposing the
restored cell, and check that the staged changes applied. The scan does not archive a workspace whose
group is absent rather than explicitly archived. Reconcile such workspaces and any restored permissions
with the current directory before reopening.

## Restoring a hosted database in place

When the database service itself goes back to an earlier point in time, no capsule is opened and
nothing resets the database. `kydrive-server fence-restored-database` does. **No KyDrive server may
start on the restored database before this command has finished**: it would serve sign-ins, links
and member lists from the time of the backup.

1. Stop every KyDrive server of the cell, and keep whatever starts them (a deployment, a scaler)
   from doing so. Then restore the database.
2. Look first. This only reads, on a session that cannot write, and ends with exit status 1:

   ```sh
   /app/kydrive-server fence-restored-database
   ```

   Run it with the server's own settings, `KY_CELLS` included. It prints the cells, the schema, the
   newest activity (is that the time you restored to?), what it would end, and, if the witness is
   configured and the database has this release's schema, what the
   witness says about each encrypted folder: `ahead` lists the folders that changed after the
   backup, `conflict` those of which the witness has another history, `no answer` those it could not
   check. Folders appear only as IDs. Only `ahead` shows that the database was restored. A `conflict`
   can have other causes: find out before you go on.
3. Do it:

   ```sh
   /app/kydrive-server fence-restored-database -confirm <cell> \
     -restore-id <label of the backup> -reason "<why it was restored>"
   ```

   In one transaction it ends every session, linked computer and phone, app password, service token,
   sharing link, public link, KyPost ticket and unfinished upload; keeps what an offline device must still be
   told (below); marks every account as not yet sent by KyIdentity (step 6); empties the groups;
   closes every encrypted folder; makes KyDrive read
   KyIdentity's organizations and erasures again from the start; starts new numbers for the storage
   reports of every organization (as `storage-seq -all` does); and records the restore in the
   platform log. It is done completely or not at all. The same `-restore-id` a second time changes
   nothing, so a run whose end you did not see can be repeated, until a KyDrive server has started on
   the database: from then on the old label is refused, as a backup of a fenced database carries it
   too. Give every restore a label of its own. A server from a release that doesn't know this command
   leaves no trace of its start, so after one ran on the database, use a new label in any case.

   While another session is connected to the database it waits, for up to 2 minutes, and prints which
   database users are connected and how often. It needs that also when every server has stopped:
   PgBouncer keeps connections open for a while after their owner has gone
   (`server_idle_timeout`, 60 seconds in the cells' configuration). If they don't leave, it refuses. Then look who
   they are (`SELECT pid, usename, application_name, state FROM pg_stat_activity WHERE datname =
   current_database()`). End a session of monitoring or of a backup with `pg_terminate_backend(<pid>)`,
   stop a KyDrive server instead, and run the command again. Start it once only: two at the same time can
   keep each other waiting behind PgBouncer until both refuse, with nothing changed.

   It refuses, before it changes anything (the schema included), when somebody else stays connected to
   the database, when the cells are not
   the ones the database served, when none of the files it looks for is in the configured storage,
   when the deployment key or the staff organization is not the database's, when a bulk restore has
   superseded the database, when the database is from a newer release, and when the clock of the database or of the witness is
   more than 5 seconds away from this computer's: set the clocks right first. If the witness is ahead of no folder, nothing shows
   that this database was restored; add `-without-evidence` if you know that it was. The
   platform log keeps that.
4. Run `missing-files` to the end (below) and bring back what the database names.
5. Send the people of the cell the message below ("What to tell the people"): some access is as old as the
   backup again, and only they know what they had changed. Then start KyDrive. **Do steps 3 to 6 in one go:** if more than a few hours have passed since step 3, first run it
   again with a new label. It serves customers once it has read both lists to their end. It logs its progress,
   and alerts after 30 minutes.
6. **Right after that**, have KyIdentity send KyDrive every account again: "Resync directory" at KyDrive under
   the connected systems in KyIdentity's administration. Its lists of organizations and deleted accounts
   don't say who is disabled, so this step can't be left out. Until it is done:

   - An account that was disabled after the backup is still shown as active, in the lists of people and
     members and to KyPost. Nobody gets in with it: step 3 ended its sign-ins, devices, tokens and links,
     and a new sign-in goes through KyIdentity, which refuses it.
   - Every computer and phone that was linked gets "try again" instead of being signed out.
   - Who deleted their account loses their access at once, but their files are erased only when everybody
     they had shared some of them with has been sent. **After 24 hours that is no longer waited for**, and
     whoever has not been sent by then doesn't get those files. The 24 hours start when KyDrive has read
     both lists to their end. They start again when it couldn't read them for more than an hour, and for an
     organization that was stopped or had KyDrive turned off, when it comes back; but 30 days after
     the restore all of this ends.
   - Such an erasure also waits, for as long, while an encrypted folder that names the person is still closed
     and isn't in their own My files. If they were its only member at the time of the backup, it is
     deleted with their account after that, also when somebody was added since.

   Six hours after step 3 the server logs `ALERT restore: KyIdentity has not sent … accounts`, with their
   number and the time of the restore, once an hour until none is left. If accounts are left although the resync ran to
   its end, KyIdentity doesn't know them at this connection, or couldn't deliver them. Look there for
   failed deliveries and run it again. The rest ends by itself 30 days after the restore: nothing waits
   for those accounts any more, their devices are signed out and keep their files, and the alert ends.
   That holds also for an account that the backup has as disabled, because only the backup says so. If
   KyIdentity sends it as disabled later, its devices still delete their copies, if less than a year has passed
   since their link ended.
   Accounts of people for whom KyDrive is turned off are not in the number, except those that the backup
   has as disabled: that KyDrive is off doesn't say whether they still are.

7. **Release the clean-up of files.** What was saved after the backup is still in storage, but the
   database doesn't name it any more. Usually a server deletes such files within an hour. After step 3
   it doesn't, and logs `ALERT restore: the clean-up of files … is held since a restore` once an hour
   instead. `missing-files` counts them for each organization (`not in the database`), and `newest`
   says until when they were saved. A file younger than about three hours is `too new to say`, so a run
   soon after the restore can show 0: run it again later, before you decide. When nobody needs them any
   more, let the server delete them:

   ```sh
   /app/kydrive-server release-file-clean-up            # only says which cell, which restore and when
   /app/kydrive-server release-file-clean-up -confirm <the cells of KY_CELLS> \
     -restore-id <the same label as in step 3> -reason "<why they are not needed>"
   ```

   It can run beside the servers, and the platform log keeps the reason. It refuses until KyDrive has
   read KyIdentity's lists from the start (customers are served then). Until the release:

   - No other file that the database doesn't name is deleted either, and a write that was unclear at the
     backup stays as it is. The bucket grows a little. Unfinished uploads (`staging/`) are cleaned up as always.
   - An erasure is carried out as always and counts as done. Only the date on which the storage loses the
     hidden files waits, for the first clean-up after the release. `GET /api/drive/erasure-status` says so
     (`storage_erasure_waits_for`, `held_since_restore`).
   - A server from an older release doesn't know this rule and deletes them. Start none on this database.

If an organization's uploads stop with `ALERT storage pool` in the log afterwards, KyIdentity holds a
number above this computer's clock (the clock was ahead before the restore). It has refused one more
report, and the number it holds is now recorded. Stop every KyDrive server, run
`kydrive-server storage-seq -all`, which starts from that number, and start them. It is safe to
repeat.

**What offline devices are told.** A device that was linked at the time of the backup gets "try again"
and keeps its files until step 6 has shown what its account is now, and is then only signed out if the
account is active. While KyDrive is turned off for the person or the organization is stopped, it goes on
getting "try again". 30 days after the restore it is signed out in any case. A device whose link an earlier
restore had ended gets "try again" only until step 6, and the year in which it is still told of a later
end of access goes on counting from that restore. One that was linked after
the backup is not known any more: it is signed out and keeps its files.

What else a device is told depends on what it was at the time of the backup:

- **"Sign out and delete" (revoking a device and having its files removed) was confirmed for it, or its
  account or organization was deleted for good.** It still deletes its copies, at its next contact. A
  computer keeps them in the second case, unless its account was already disabled when that happened.
- **Its account was disabled, then or earlier.** It deletes its copies once step 6 has shown that the
  account is disabled now. Until then it gets "try again" and keeps its files. If the account is active,
  or if KyIdentity hasn't sent it 30 days after the restore, the device is only signed out and keeps
  them, unless KyIdentity still sends it as disabled within the year.
- **"Sign out and delete" was asked for, but not confirmed.** It can still be confirmed, for as long as
  without a restore. Whoever did so after the backup has to confirm it again.
- **It had been signed out without that.** It deletes its copies only if the account turns out to be
  disabled now, and not more than 30 days after it was signed out, as without a restore. Until step 6 has
  shown that, it gets "try again" too.

An account that was disabled or deleted after the backup is treated the same way once KyIdentity has sent
it.

**A "sign out and delete" that was asked for after the backup is lost.** The backup has that device as
linked, or not at all, so it is only signed out and keeps its files, and nobody can ask for it again, as
it is not linked any more. Whoever removed a lost or stolen device since that time must treat its copies
as still being there. There is one way left for one that was linked at the time of the backup: revoking the person's
access in KyIdentity, if its release sends that reason (`access_revoked`), still removes its files, for a
year after the restore, together with those on all their other computers and phones.

**Access that is as old as the backup.** KyIdentity doesn't hold what is decided in KyDrive itself, so
step 6 corrects none of this, and from step 5 on it applies:

- **Files and folders shared with a person.** Somebody whose access was withdrawn after the backup has it
  again as soon as they sign in, and somebody whose role was lowered has the higher one. A share made after
  the backup is gone. A file that was moved or deleted after the backup is back in its old place, for
  everybody that place is shared with.
- **Members of an encrypted folder and their roles.** Nobody reads it before one of its managers has
  opened it (below). A manager who does so checks the list of members and removes again whoever had been
  removed.
- **Settings:** those of the server (guest links, public links, removing files from devices), of
  workspaces (trash, versions, space), and each person's own for receiving files from KyPost. An
  administrator checks the server's right after step 5.
- **Strikes against public links.** One that was given after the backup is missing, and so is what it
  suspended. Record it again (`docs/PUBLIC-LINKS.md`, "Staff routes").

Access through a group is not among them on a hosted server: step 3 empties the groups.

**What to tell the people**, before step 5:

- KyDrive went back to <time>. Everyone signs in again and links their computers and phones again, and
  sharing links have to be made again. Files uploaded after that time are gone from the lists, and
  changes made after it are missing.
- **Whoever revoked a lost or stolen device since that time and had its files removed**: open Devices in your
  settings. If it is listed under "Revoked, files not removed yet", choose **Remove files** again. If not,
  KyDrive can't have its files removed any more: treat the copies on it as still being there.
- **Whoever shared files or folders checks first, right after signing in, with whom they are shared**, and
  takes back again what they had withdrawn or lowered since that time. Until then those people
  have the access they had then.
- Files moved or deleted since that time are back in their old place. Look at those in shared folders first.
- Managers of an encrypted folder open it, and check its members.

**Encrypted folders on a hosted server stay closed after a restore**, also for reading, until a
manager of the folder has opened it in the web app; until then the others see that a manager has to
open it. If the folder's members changed after the backup, first someone who saw the last change
opens it in the same browser as before ("Vaults and documents after a restore" above). On a
self-hosted server restored folders can be read meanwhile.

A folder that people share with each other ("People folders" in `docs/VAULT-INTEGRATION.md`) can also be
opened by a member who is no manager. It is open for reading then, also when a manager opens it. The
database can't know who left such a folder after the backup: they are in it again until they leave once
more or a manager removes them. So nobody can save in it before a manager has looked through the list of
people and confirmed it.

Meanwhile the server gives out only what a device needs to open the folder again, and only to people
whose account and access to the workspace are live now:

- **To every member in the restored list:** the list of members with their public keys and roles, the
  folder's keys wrapped for each of them, and the hashes that the witness compares. Any member may
  be the one who saw the last change.
- **To the managers in the restored list:** also the file list, with encrypted names and the versions'
  sizes and times, because only a manager can open the folder. In a folder that people share with each
  other every member gets it, but only once the list of members is confirmed.
- **To nobody:** file content, through any route, except to one manager during a release (below).

Somebody who was removed from the folder after the backup, but still has access to the workspace, is in
the restored list too. They get what they could already read at the time of the backup, and nothing
newer. This ends when the later records are back, or when the folder has been opened and they are removed again.

**If no browser saw the last changes of the members**, nobody can open the folder again: every
manager's browser says that the members changed after the backup, and it stays so. First ask everybody
who used the folder after the backup to open it once, in the browser they used then. Only if that
doesn't help, KyDrive's staff can release the folder to **one manager for at most 24 hours**. That manager
saves its files on a computer and puts them into a new workspace. Nothing else opens: no other person,
no linked computer or phone, no link, and nobody can write to the folder.

In a customer's organisation, **administrator** means its active **account holder** at KyIdentity, so there is
at most one. Take that person and their address from KyIdentity, never from the request. Without an active
account holder no release is possible (409 `administrator_refused`): the organisation first needs a new
account holder at KyIdentity. In the staff organisation, administrators are its active administrator accounts.

1. The account holder names the manager who will save the files, and confirms the person through a channel you
   trust. Often the account holder is that manager. Then nobody else can be told, so check the person **before
   you open anything**, through an independent channel you already trust, not through contact details given in
   the request. **Ask whether this person was removed from the folder, or was made less than a manager, after
   the backup.** KyDrive can't see that: the restored data still says manager.
2. Both must be in order at KyIdentity now, the administrator as an administrator of this
   organisation and the manager as somebody who may open KyDrive. If KyIdentity was restored too, release its own
   hold on the organisation first. KyDrive asks for itself and refuses without a complete answer.
   **The manager must first have finished what KyIdentity asks for at sign-in:** a new password they have to
   choose, a required two-step sign-in whose deadline has passed, and the second factor or passkey that KyDrive
   itself requires there. Otherwise the release is refused. If one of these becomes due while it is open, the
   release ends for good; once the manager has done it, you can open a new one.
3. Look at what is closed: `GET /api/staff/vault-releases` names each closed vault with its workspace and
   its managers' account IDs. The staff routes take the organisation in `X-Ky-Org`.
4. Compare the account holder with the manager. KyDrive doesn't check this choice for you:
   - **The same person:** nobody is written to. In step 5 `administrators` is `"only_the_manager"`.
   - **Two people:** write to the account holder, at the address from KyIdentity. In step 5
     `administrators` is `"told"`.

   In the staff organisation, write to all of its active administrators. Only if the manager is the single one
   is it `"only_the_manager"`.

   Choose the end first: at most 24 hours after you open the release, so leave time for the notice. Use this
   text, with no names of files or folders:

   > After a restore, the encrypted workspace <workspace ID> of your organisation can't be opened any more.
   > <Account holder> confirmed that <manager> may save its files. Until <date, time and time zone>, <manager> can
   > read the files in it as they were at the time of the backup, and save them on a computer, where they are no
   > longer encrypted. If this is not right, write to <staff address> at once and we end it.

5. Open the release: `POST /api/staff/vault-releases` with `{"vault", "user", "confirmed_by", "reason",
   "until", "administrators"}`. `until` is the end the notice names, such as `2027-01-31T15:00:00Z`.
   `administrators` is the value from step 4; send `"told"` only once the notice has gone out. `user` is the
   manager's KyDrive account ID, `confirmed_by` the KyIdentity subject of the account holder (in the staff
   organisation, of the administrator who confirmed). The reason is for you, for example a ticket number; put no
   names of files in it.
   It needs a confirmation at KyIdentity from the last five minutes.
6. The new workspace needs room beside the old one, which still counts. If the organisation's storage
   isn't enough, **write down the old limit, the new one and the reason**, then raise it the usual way.
7. The manager opens the workspace in the web app and chooses **Save the files**. The page explains
   what it means before it opens anything. They need their own encryption key: without it nobody can help. Then
   they compare the list of files that were not saved, make a new workspace, choose its members one by one,
   and upload the files.
8. If the time isn't enough, open a new release (all steps from 2). What was already saved is skipped if the
   page stayed open. After a reload the download starts from the beginning.
9. `POST /api/staff/vault-releases/{id}/revoke` ends a release at once, also a download under way. A release ends by
   itself at its end time, when the manager loses the role or the access (also as in step 2), and with the next
   restore.

| Answer | Meaning |
|---|---|
| 409 `administrator_refused` | KyIdentity doesn't name them as an active administrator of this organisation. For a customer: they aren't its active account holder, or it has none |
| 409 `person_refused` | the manager may not open KyDrive now, or hasn't finished a required new password or two-step set-up (step 2) |
| 503 `directory_unavailable` | KyIdentity gave no complete answer. Nothing was released; try again |
| 403 without `step_up_required` | KyDrive's data doesn't list the person as a manager of this workspace |
| other 409 | the text says which: the workspace isn't closed, a release is open already, the end isn't within the next 24 hours, or `only_the_manager` although another administrator confirmed |

**The old workspace stays stored**, closed, and nobody can delete it on its own yet. It goes when the
organisation is deleted. Leave the raised limit as it is until then.

**What a release can't prevent:** if the administrator confirms the wrong person, that person can read what they
could read at the time of the backup, and keep a copy of it.

**What is kept, and for how long:**

- **The record of the release** stays for 90 days after its end: who opened it, for whom, who confirmed it (as
  IDs), your reason, and when and why it ended. `GET /api/staff/vault-releases` shows it. It goes earlier if
  the manager's account is erased or the organisation is deleted.
- **The audit entries** for its opening and its end stay as long as `KYDRIVE_AUDIT_RETENTION` says
  ([How long audit records are kept](DEPLOYMENT.md#how-long-audit-records-are-kept)), which on a hosted server
  can be as short as a day. Only the entry for the opening has the value of `administrators`; the record doesn't.
  If you need that for longer, write it into the reason too.

Both are removed by an hourly clean-up, so they can stay up to an hour longer.

**KyDrive can't prove that the notice went out.** It sends none itself. It refuses a release without the staff
member's word, and keeps that word with their ID in the audit entry, but it checks neither the mail nor who got it.
It doesn't notice `"told"` when the account holder is the manager and nobody else was there to be told.

**A workspace whose encrypted folder isn't in the backup** is refused in every browser that has shown the folder
before: "This isn't the encrypted folder this browser knows". Find out first whether a later backup has it.
If it is really lost, a manager starts a new one there by typing the workspace's name. The other members
then clear this site's data in their browsers and sign in again; on a self-hosted server they need
their recovery key for that.

## Going back to the release before phone sign-ins

This is for a multi-tenant PostgreSQL server. The release that lets a phone sign in brings drive schemas
67 and 68. A server of the release before it (schema 66) that is already running goes on working after
the upgrade. It does not start on the upgraded database: it stops with `PostgreSQL schema half recorded`.
So during a rollout an older server that restarts does not come back, and the older image alone is not
the way back. Nothing has to be restored either: both schemas only add columns, an index and triggers,
and the older release works with them.

1. Stop every KyDrive server.
2. Set the two schema numbers aside:

   ```sql
   BEGIN;
   CREATE TABLE drive_schema_later AS SELECT version FROM drive_schema WHERE version > 66;
   DELETE FROM drive_schema WHERE version > 66;
   COMMIT;
   ```

3. Start the older release. Browsers and linked computers work as before. A phone that signed in is refused
   until step 5, and deletes nothing for that. Its link, and every sign-out or deletion meanwhile, is kept.

Before you go forward again:

4. Stop every KyDrive server.
5. Put the numbers back, then start the newer release. Without this it refuses to start, because it would
   make the same changes a second time.

   ```sql
   BEGIN;
   INSERT INTO drive_schema SELECT version FROM drive_schema_later;
   DROP TABLE drive_schema_later;
   COMMIT;
   ```

Don't use these steps for any other pair of releases. `scripts/test-older-release.sh` runs them with the
real older release.

## Finding and bringing back missing file content

`kydrive-server missing-files` looks up the content of everything the database names: file
versions, vault versions, editor checkpoints and public links. It only reads, changes neither the
database nor the storage, and can run beside the server, also from a newer release than the one
running. Content is missing when it is not there, and of the wrong size when only part of it is, as after a
copy that was cut off. It also counts what is stored and not in the database. Run it with the server's own
settings:

```sh
/app/kydrive-server missing-files            # at most 20 lookups a second
/app/kydrive-server missing-files -rate 100
```

It prints one line for each content that is missing or of the wrong size, and the counts at the end:

```text
missing	file	<file ID>	revision=3	current	org=<org ID>	saved=<time>	object=<key>
wrong size	file	<file ID>	revision=1	older	org=<org ID>	saved=<time>	object=<key>	bytes=524288
checked 1204, missing 1, wrong size 1, not checked 0
not in the database	org=<org ID>	files=12	bytes=48213	newest=<time>
stored 1215, not in the database 12 (48213 bytes), too new to say 0
```

`current` is what people open; `older` is only in the version history. File names are never
printed. If some could not be checked, the reason is on standard error and the exit status is 1;
run it again.

`not in the database` are files that no row names. After a restore they are what was saved after the backup;
`newest` says until when. The server's hourly clean-up deletes such files. Only after
`fence-restored-database` does it wait for `release-file-clean-up` (step 7 above); restoring a capsule
sets no such hold. A hosted bucket keeps what it
deletes until the lifecycle rule for noncurrent versions removes it; a data directory doesn't, so copy `blobs/` before you
start a server on a restored database if you still need them. Without a restore a few such files are
normal. One that may belong to a save that is still running, so every file younger than about three hours,
is `too new to say`: soon after a restore run it again later.

To bring one back on a hosted cell, use an operator's credentials for the bucket. The
server's own key may not delete versions. A plain delete leaves the bytes in the bucket, behind a
delete marker, until the lifecycle rule for noncurrent versions removes them after 32 days.

1. Set the bucket and the key, copied from `object=`:

   ```sh
   BUCKET=<bucket> KEY=<key>
   ```

2. List the key's versions and delete markers:

   ```sh
   aws s3api list-object-versions --bucket "$BUCKET" --prefix "$KEY"
   ```

   Go on only if the entry under `DeleteMarkers` has `"IsLatest": true` and `Versions` holds an entry
   for the same key. Without one the bytes are gone from the bucket. Restore them from a capsule or
   ask the person to upload the file again.

3. Remove the delete marker, naming its own `VersionId`. Never pass the `VersionId` of an entry under
   `Versions`: that deletes the bytes for good.

   ```sh
   aws s3api delete-object --bucket "$BUCKET" --key "$KEY" --version-id <the delete marker's VersionId>
   ```

4. Check that the object is back:

   ```sh
   aws s3api head-object --bucket "$BUCKET" --key "$KEY"
   ```

5. Run `missing-files` again: the line is gone. The file opens at once, without a restart.

For content of the wrong size, list the versions the same way. If an older version has the right size, copy
it over the key (`aws s3api copy-object` with its `versionId` in `--copy-source`), and run `missing-files` again.

Bring back only keys that `missing-files` prints. Other delete markers belong to content that was
removed on purpose. On a single-tenant install the content is a file in `blobs/` in the data
directory; copy the one with that name from a backup into `blobs/`, owned by the server's user.
