# Changelog

Interface and behaviour changes, newest first.

## Unreleased

- **An upload whose page was closed too early is finished the next time.** An upload saves the file
  and then puts it into its folder. A page that closed in between left the file in no folder, where
  nobody could find it. The browser now remembers, sealed, where the file belongs, and puts it there
  when the workspace is opened again in the same browser. If the folder is gone or the person may not
  write there any more, the page says so and offers another folder or to discard the file. After 30
  days the server deletes a file that is in no folder, and the page says that too. Signing out
  forgets the place.
- **An encrypted workspace with many changes of its members opens faster.** The check of 97 changes
  takes 0.14 s instead of 0.8 s.
- **`pkg/vaultclient`: a vault has a kind.** `CreateVault` takes `vault.Workspace` or `vault.People`,
  and `Session.Kind` says what the founder signed. KyDrive serves `Workspace` vaults only, so
  nothing changes for people. `vault.VerifyRecord` and `Record.Sign` are now methods of the kind.
- **Several people saving in one encrypted workspace no longer get in each other's way.** Each save needs the
  newest state of the workspace, so of two at the same moment one was refused and had to start again. The page
  now waits for its turn first; when that takes more than five seconds, it says how many come before it. With an
  older server, or when the server doesn't answer, it saves as before. Most of an upload is sent
  before the turn, so a slow connection holds nobody up. Database schema 65.
- **A save in an encrypted workspace that was refused or interrupted no longer leaves a mark for good.** Every
  change and every file version now names the place in the workspace's history it was made for, and is worth
  nothing anywhere else. Before, each refused save was noted for good, up to about 2,000 for a workspace and
  2,800 for an account, after which it was read-only. Those notes stay valid and no new ones are added. When
  several people save at once, only the signature is made again, not the encryption and the upload. If a
  change that was reported as not saved is there after all, the page says so and the workspace stays open.
  **Stop every old server before this update, and don't go back to an older one after it:** it can't read a
  workspace in which somebody has saved since. A page that was open during the update asks to be reloaded.
- **Version history for files in encrypted workspaces.** Replacing a file kept the version before it, which
  counted as used storage and could be neither seen nor deleted. The file's menu now lists its versions
  with their size. Everybody who can open the file can download an older one; a manager can delete it
  for good. Encrypted versions carry no date.
- **Large uploads no longer fill the server's disk with S3 storage.** A file larger than 64 MiB was
  written to the local disk in full before it went to the bucket. It now goes there in 64 MiB parts
  while it is being saved, and what a killed server left behind is removed. Every installation with a
  bucket needs a lifecycle rule for incomplete multipart uploads, as before (`docs/DEPLOYMENT.md`).
- **An encrypted file that never got its place is cleaned up.** If a browser is closed between the last
  two steps of an upload, the file is stored, but no folder shows it, and it counted as used storage
  for good. It is now deleted after 30 days in which it could have been placed. Files from before this
  release stay. Database schema 64.
- **The trash of an encrypted workspace no longer lists files that were deleted at the trash age.** They
  stayed in the list and could be neither restored nor deleted.
- **Erasing a person finishes while their organization is suspended or KyDrive is turned off for it.** It
  waited until KyDrive was on again. It still waits while the organization's deletion is scheduled.
- **The witness routes ask which encrypted workspace a log belongs to** and pass on only its own logs. A page
  that was open during the update asks to be reloaded.
- **On PostgreSQL a request ends a database statement that takes longer than one minute** and answers `503`, so
  a stuck one gives its connection back. Personal exports, backups, background jobs, erasures, migrations and
  commands have no such limit.
- **A server that is shutting down waits for a public link's upload to be saved,** as for other uploads.
- **Download all my files.** The files view has a button that saves the newest version of every
  file, with its real name and folders, from every encrypted workspace that is ticked. Chrome and
  Edge on a computer save straight into a chosen folder; other browsers make zip files of about
  1 GiB, saved one at a time. A file that is too large for the browser (3.5 GiB without a folder,
  500 MiB on a phone) is named before the download starts. Each file is checked before it counts
  as saved; damaged or missing ones, and names that had to change for Windows, macOS or a zip,
  are in a list at the end that can be saved. A stopped download goes on where it was, and one
  that meets a limit of requests or an outage waits and goes on. The files are saved without
  encryption, and with the date of the download: encrypted files carry no other.
- **People can download their encrypted files after their organization stops.** On the shared
  service, a sign-in while a deletion is scheduled opened a zip file of My files; encrypted files
  could not be taken out. It now opens a page with **Download all my files**, which opens the
  encrypted workspaces the person may open and saves their files as above; a My files that is not
  encrypted keeps its zip file. The same page opens for a suspended organization while KyIdentity's
  list says its people may export (`export` in `/api/suite/orgs`; 30 days after a plan ends or is
  refunded, and while a payment is late). Nothing can be changed there: the browser is linked for
  reading only, and only until the sign-in ends, after one hour. The page still checks the files
  against the person's other devices. Database schema 63; needs KyIdentity's export sign-in for
  suspended organizations.
- **Download all my files asks about a workspace it can't vouch for.** One this browser has
  nothing to compare with, or one restored without some changes, was left out with a note to open it
  first; the dialog now asks, and includes it after a yes.
- **A new encrypted workspace says that it is ready,** instead of "Nothing earlier to compare with". It says
  that it is empty and what to do if you expected files, and opens with **Start**. Every other first
  opening still asks, in plainer words.
- **A page refuses another encrypted workspace** in place of the one it has just created.
- **A browser remembers which encrypted folder belongs to a workspace** once it has shown its files. If the
  server later shows another one, none, or a workspace that isn't encrypted, the page opens and creates nothing and
  says so. The same holds for items of such a workspace in **Shared with me**, and it is no longer offered for
  copying or moving a readable file. A manager can go on with another or a new one after typing the
  workspace's name, for example when a restore lost the folder; not when the workspace is shown as not
  encrypted.
- **A two-step reset in KyIdentity, or a changed or reset local KyDrive password, only asks the person to sign in
  again.** Their guest and public links and
  the links' contents stay; before, all were revoked. Linked computers and phones get the plain refusal of an
  expired link, keep their files and are linked again. Sessions, waiting link codes and service tokens end as
  before. The same goes for an account that KyIdentity marks `sign_in_again` after its own restore: its links
  serve nothing until it is active again. Disabling or deleting an account still ends all of them.
- **`GET /api/drive/files/{id}` also answers `digest` and `modified`,** as the lists do, so an app can check a
  file that was shared by itself.
- **On a hosted (multi-tenant) KyDrive, being in a group gives no access.** Such a server doesn't follow
  KyIdentity's groups, so it no longer counts memberships an older version left. Self-hosted servers don't
  change.
- **Deleting many files for good is much faster on PostgreSQL,** and holds nobody else up: a folder from
  the trash, a deleted workspace, an encrypted folder, trashing and restoring a folder, and what a deleted
  account or organization leaves. The number of questions to the database no longer grows with the files.
- **Saving an encrypted file no longer fails for a moment while the organization's storage is being counted.**
  The server waits for the answer, up to 11 seconds, as it already did for other files.
- **A deleted account's files are handed on and deleted in steps.** Each shared item goes to its new
  owner whole, in a step of its own, and an interrupted run is continued by the next. The activity log gets
  a line for each item and for each 1,000 deleted files. If the new owner shares or moves the folder with
  the first items meanwhile, the next ones go into a new folder that only they see.
- **An encrypted workspace opens and saves on a computer whose clock is a little slow.** A clock even
  a fraction of a second behind the witness's was refused, and the page said that the workspace did not
  verify. Up to 2 minutes slow now works, and nearly 5 minutes fast as before. Outside that the
  page says what is wrong: "Your computer's clock is wrong. It shows <time and time zone>. Set the
  time and the time zone to automatic and try again.", with **Try again**. The files on the screen,
  an upload and what was typed stay, and the browser is not linked again. A signed request more than
  5 minutes off is now answered with the code `device_clock` (still 401); apps treat it as before,
  as a pause.
- **Files uploaded together never take each other's names.** With **Keep both** a numbered file could get
  the name of a later file of the same upload, which then failed. An upload also ends, and says so,
  when its workspace is left. Hosted accounts are no longer shown a recovery key to save after they
  entered an old passphrase: their account key holds it.
- **An upload into an encrypted workspace that was interrupted while it was being saved is saved after all.** If the
  server never got the request, or answered that it was busy, the page noted the file version as cancelled and then sent
  the same one again. The workspace then stayed closed with "A change this device cancelled was saved
  anyway". The page now saves the file again by itself.
  It says that the file may already be saved only while that isn't known, and an upload that was given up takes no
  storage any more.
- **A computer or phone whose link expired still learns of a later end of access, for a year.** That is
  a link that ran out, or one that a password change in KyIdentity (`sign_in_again`) or a restore of a hosted
  database ended, or a changed or reset local password. It gets
  the same plain refusal as before, is not listed and takes no place. If the account is then signed out
  everywhere, disabled or deleted, the device hears the same as one that was still linked. **Stop every older
  KyDrive server before the first one of this release starts, and don't go back to an older one:** it
  unlinks such computers and phones for good or forgets them, on self-hosted servers too, and takes a revocation on purpose for an ordinary sign-out.
  `docs/PERMISSIONS.md` has the whole list.
- **An account can approve at most 60 computers and phones in 24 hours.** After that the server answers `429`
  and says so. The browsers it opens encrypted workspaces in don't count.
- **An erasure in KyIdentity also removes the names of the person's computers and phones at once,** even if
  the removal of the account itself has to wait.
- **Computers and phones erase KyDrive's files when somebody revokes the account's access on purpose** and
  KyIdentity says so (`ky_reason: "access_revoked"` on the notice about linked devices). Edits that were never
  uploaded stay on the computer, in `Unsynced`. A password change erases nothing, nor does a notice without a reason. A policy
  that keeps files on devices is respected.
- **`kydrive-server fence-restored-database` prepares a hosted database that went back to an earlier
  point in time.** It runs before any server starts on it, and does in one step what a capsule restore
  does: sign-ins, linked devices, tokens and links end, organizations and erasures are read again from
  the start, and storage reports get new numbers. An offline device that was already due to delete its copies at
  the time of the backup still learns so, after a disabled account only once KyIdentity says that it is
  still disabled. A "sign out and delete" that was asked for after the backup is lost. Without `-confirm` it only reports
  (`docs/RESTORE.md`, "Restoring a hosted database in place").
- **After a restore of a hosted database, KyIdentity has to send every account again** ("Resync directory"). Until an
  account has come, its devices are told to try again. An erasure waits up to a day for the people
  the files were shared with, and for an encrypted folder of theirs that is still closed. The day starts when
  KyIdentity can send the accounts, not with the restore. The server alerts after six hours (`docs/RESTORE.md`, step 6).
- **A restore of a hosted database empties its groups.** Who was in them is as old as the backup, and a hosted
  server doesn't read KyIdentity's groups. The groups and their workspaces stay.
- **Nothing is removed from the trash of an encrypted folder that a restore closed** until it is open again.
- **A confirmed "sign out and delete" holds for a year from the day the account is disabled**, if that
  comes later, as it already does when an account is deleted. A server whose policy keeps files on
  devices doesn't extend it.
- **On a hosted server, encrypted folders stay closed after a restore until a manager opens them.**
  The page says so to everybody else, and only managers get the list of files until then. On a self-hosted server restored folders can be read meanwhile,
  as before.
- **`kydrive-server storage-seq -all` gives every organization a new storage report number after a
  restore**, instead of one command for each.
  restore**, instead of one command for each. It runs only while nobody else is connected to the database.
- **An encrypted workspace opens faster the next time.** The browser now keeps the history it has
  checked, sealed with a key only the account has, and at the next opening reads only what is new.
  Nothing is shown from it alone: every opening still compares the whole of it with the witness's
  signed answer of that moment, and a workspace that is refused is read again from the start. On a
  50 Mbit/s line a workspace of 5,000 files opens again in 2 s and one of 10,000 files in 3 s. The first
  opening in a browser, the first one after the members change, and the first one after some updates
  read everything. The histories of all workspaces take 64 MB at most. Signing out deletes them.
- **An encrypted workspace with many changes of its members opens faster.** The check of 97 changes
  takes 0.14 s instead of 0.8 s.
- **`pkg/vaultclient`: a vault has a kind.** `CreateVault` takes `vault.Workspace` or `vault.People`,
  and `Session.Kind` says what the founder signed. `vault.VerifyRecord` and `Record.Sign` are now methods of the kind.
- **The server side of encrypted folders that people share with each other**, for multi-tenant servers.
  Off by default (`KYDRIVE_PEOPLE_FOLDERS`), and the pages to use it come later. Such a folder needs
  no administrator and no workspace: its managers decide who is in it. Whoever leaves can open nothing
  more at once, and the others only read until a manager's page has made a new key. Switch it on only
  when every replica runs this release, and don't go back to an older one afterwards
  (`docs/VAULT-INTEGRATION.md`, "People folders").
  read everything. The histories of all workspaces take 64 MB at most. Signing out in any tab, a wipe
  and a changed password delete them, and so does a browser that was removed or signed out from
  elsewhere, when it is next used. A sign-in that only ran out keeps them. A deletion that is cut
  off is finished when KyDrive is next opened.
- **KyDrive sets its transaction level itself once it is connected to PostgreSQL,** no longer as a
  startup parameter, so PgBouncer needs no exception for it. PgBouncer must be in session mode. A
  direct connection behaves as before.
- **On a multi-tenant server KyIdentity alone signs people in and makes administrators.** Password
  sign-in, password change and password confirmation answer `404` there, for staff too. A person of
  the staff organization with the role `kydrive.admin` in KyIdentity is an administrator from their
  next sign-in, and no longer one from the next sign-in or confirmation without it. Every change by
  an administrator asks for a confirmation from the last five minutes, the group permissions of a
  workspace they don't manage themselves included. What was entered is still there afterwards.
  `set-directory-role` and `init-admin` are refused there, an empty database gets no local
  administrator, and a start disables local accounts that are left. **Create and assign the role
  before you update.** If KyIdentity is down, there are no administrator pages; work on the server
  directly. Self-hosted servers are unchanged.
- **Backup capsules are off on a multi-tenant server, as in KyPost.** The Recovery page says why. A
  stored pairing, key or schedule is ignored and named in the log. The hosted build no longer has
  `backup-drill`, `export-capsule` and `deposit`.
- **A new organization's first upload no longer fails as "quota exceeded".** Until KyIdentity has
  given an organization its first storage grant, a few seconds after KyDrive learned of it, an upload
  waits. If the grant takes longer, the answer is a `503` that says that the storage is being set up,
  with a time to try again, not a `413`. An organization that KyIdentity gives no storage is refused
  as before. Hosted servers only.
- **A hosted organization that has paid can make public links.** KyDrive now takes the time of the
  first payment from KyIdentity's list of organizations. As documented, links open seven days after
  it, and without a payment there are none. Payments from before the update are read once, so
  KyDrive and KyIdentity can be updated in either order (`docs/PUBLIC-LINKS.md`).
- **Delete everything keeps what others still use.** A folder shared only with somebody who is gone
  is deleted with its owner's My files, but no longer with a file or folder inside it that is
  shared with an active colleague: that one is handed on to them.
- **A recovery key is shown again only if the server has it.** While a new one wasn't confirmed yet
  and the server refused another try for the moment, the page took it for saved. It now looks first,
  and otherwise registers it at the next opening.
- **Hosted servers have no folders for KyIdentity groups.** A group's folder has only editors, and
  only a manager can encrypt a folder, so on a hosted server, which stores only encrypted files, it
  never opened. The server no longer makes such folders and leaves out of the list those that
  exist. Nothing is deleted. Self-hosted servers go on as before.
- **An encrypted workspace says truthfully whether a change was saved.** Renaming, moving, deleting,
  restoring and deleting for good, and a new folder, went by the server's answer. When the connection
  was lost, the page could show an error although the change was saved, and a proxy that answered in
  place of the server could make a change look saved that was not. The page now looks in the checked
  history for exactly the change it signed, and only that decides.
- **Phones of a deleted organization, or of a member who deleted their account, erase their KyDrive
  files.** Once KyIdentity lists an organization as deleted, which nothing can undo, every phone
  linked in it is told to erase its files when it next asks, for 365 days from then, whatever
  the removal policy says. A phone whose link has only run out, before the deletion or while the
  purge waits, is told the same; only one whose expired link was already cleaned up by the time of
  the deletion isn't, as nothing is left to know it by. The purge records this first and deletes
  nothing if that fails. This also holds for an organization
  that an older release had read as deleted but not purged yet. While a
  deletion is only scheduled, or the organization is suspended, unpaid, missing from the list or
  can't be read, no phone is told that. The phones of a member who deletes only their own account are
  told the same, at once. Computers are only unlinked and keep their files. Hosted servers only.
- **`/readyz` says when KyDrive has stopped hearing from KyIdentity.** On a hosted server the
  answer stays `200` and gets `"tenancy_sync":"failing"` once no replica has read KyIdentity's
  organizations for five minutes. After a day without a reading KyDrive refuses everybody.
- **Computers and phones of a disabled or deleted account remove their synced files.** They used
  to be unlinked and keep them. The answer is decided when the device asks: if the account is
  active again by then, the files stay and the device is linked anew. A device that was offline
  is told for 365 days from then (it was 30), and anew when the access ends again, also when the account's data is gone by then; for that KyDrive
  keeps the hash of the device's token, a date and whether to remove, and nothing about the
  person. This also holds for a removal the person asked for, from the day they confirmed it; on
  a phone, from the day they delete their account or their organization is deleted, if that is within
  the year. One
  they had not confirmed yet when the account was disabled can still be confirmed once the account is
  back, for 365 days. No files are removed for a suspended organization, a sign-out everywhere, a password change or a
  KyIdentity restored from a backup. A KyDrive restored from a backup still tells what was final
  then: a confirmed removal, and an account or organization deleted for good. An administrator's locked "keep files" policy goes on counting here, also for a device
  that an earlier disabling, lifted since, had told to remove its files. Drive schema 59 adds
  `drive_ended_devices`. **Update the desktop and phone apps first** (`docs/PERMISSIONS.md`).
- **KyIdentity's account updates are repeated after an outage.** The directory webhook answers `503`
  instead of `500` when an update can't be applied now, and within four seconds, so that KyIdentity
  sends it again by itself. On a multi-tenant server that includes a new account whose organization
  KyDrive doesn't know yet: it reads the organizations at once, and usually needs no second update.
- **An update that arrives after a newer one creates no account.** When KyIdentity says that
  somebody's access ended and KyDrive has no account for them, or deletes it, it now remembers that
  for 90 days: a hash of the ID, the revision and the dates (drive schema 61). An older update, or a
  sign-in from before, then has no effect. A newer one works as before. The server logs an update that
  it ignores because its revision is lower (`docs/PERMISSIONS.md`).
- **A deleted person's username can be used again on a multi-tenant server.** Somebody who is deleted in
  KyIdentity and invited again comes back with a new ID and usually the same username. KyDrive refused
  that account while it kept the old one. The old account now gives up the name when it is deleted, and
  is still shown by it. The new account starts empty. A disabled person keeps the name.
- **After "Delete everything" on a multi-tenant server, the person's name and address go at once,** not
  with the rest of their data. Files they shared are handed on in a folder that is now called "Handover
  from a removed account" and no longer says whose files they were. Any number of people can be removed
  on one day, and when two of the shared items have the same name, the second one gets a number.
- **The web page loads less, and encrypted workspaces open sooner.** The server now sends the page's
  files compressed, and browsers keep the scripts, stylesheets and the encryption module, whose bytes
  they check; the module is 2.6 MB on the wire instead of 9.7 MB, and only once per release. The history
  of an encrypted workspace is compressed as well, and checked while the rest of it is still
  arriving. Nothing is shown before the whole check has passed. On a 50 Mbit/s line a workspace of 200
  files opens in 2.3 s instead of 3.5 s, one of 2,000 files in 4.7 s instead of 8.8 s. A page that was
  open during an update says "Reload the page" when it needs a file the new release no longer has.
- **Retry no longer saves a file twice in an encrypted workspace.** When the connection was lost
  just as a file was saved, the upload showed an error, and Retry saved the file a second time.
  The page now says that the file may already be saved and checks that by itself. If it can't,
  Retry looks for the file first and only does what is missing. This also holds when a proxy
  answers in place of the server, with an error or with a success.
- **Encrypted workspaces with many files stay fast.** Every check downloaded and verified the
  whole history of the workspace, three times for each uploaded file. While the page is open it
  now asks only for what is new since its last check, starting with the last entry it verified.
  If the answer does not start with that entry, it reads the whole history once more, and only
  that counts. The page shows only what it verified itself; if the server changed something older,
  another device, or the next opening that reads everything, notices it. With 2,000 files on a 50 Mbit/s line a refresh
  takes 0.2 s instead of 5.7 s, and a small upload 1.3 s instead of 18 s.
- **Saving to an encrypted workspace takes about half as long.** The page asked for the same
  things several times in each check, one after another. It now asks once and asks for things
  that don't depend on each other together. A small file needs 28 rounds of requests instead of
  56. Every check stays, and each now ends by asking once more whether anything moved meanwhile.
  In a batch, each file is listed as soon as it is saved.
- **An encrypted workspace that is refused leaves the screen at once.** When a refresh or a save
  finds that a workspace has to stay closed, the page now takes its files off the screen and says
  why, as when it is opened. If the check only got no answer, the list from the last complete
  check stays with a message, and folders open again after a refresh that works.
- **After a restore, a shared folder takes back its membership changes from its members'
  devices.** The web app now keeps the list of members it last saw for each workspace. When the
  server is restored from an older backup, the first browser that saw the latest changes gives
  them back as it opens the workspace; then it opens for everyone, and a manager can finish the
  restore, also when the workspace's people changed since the backup. A self-hosted account links
  its browser again with its passphrase and keeps its encryption key, also when the server lost
  it; the person then saves a new recovery key. Before, both stopped at "tell your administrator".
  Only changes seen by a browser with this version can be given back (`docs/RESTORE.md`).
  Whoever was removed or got a lower role after the backup keeps it that way, although the restored
  groups say otherwise: the page names them to a manager, who corrects the group or lets them in
  again. Drive schema 60 marks the changes that were given back.
- **The page shows a new recovery key again until you confirm that you saved it.** A reload or a
  closed tab before "I saved my recovery key" no longer loses it: the next unlock shows the same
  key. Until then this browser keeps it, sealed to your encryption key.
- **A suspended organization pauses its people instead of signing them out.** While an
  organization is suspended, its deletion is scheduled or KyDrive is turned off for it, every
  request of its people is refused with `403` and the code `org_not_active` (it was `401`, and
  the session was deleted). Browser sessions, linked computers and phones, and service tokens
  are kept and work again when the organization does; the web page says so and offers Try again
  and Sign out. An upload under way in the browser waits, without holding up anything
  else on the page, and goes on from where it was; an unfinished one still expires 24 hours after its start. KyDrive reads KyIdentity's `ky_reason`
  for this, on logout notices and on account updates: `org_not_active` ends nothing. If
  KyIdentity's list of organizations can't be read when such a logout arrives, KyDrive stops
  trusting what it knew about that organization: every request of its people is answered `503`,
  on every replica and also from linked devices and service tokens, until the list is read again.
  If the list says that the organization is active, KyDrive asks KyIdentity whether the person may
  open it. If so, the notice is out of date and nothing changes; if not, the account is paused at
  once, without waiting for its own update. Where KyIdentity gives no answer, or never sends
  updates for the account, the sign-in, the linked devices and the service tokens end as expired;
  nothing is erased. For a minute after such a pause, an update that says "active" is answered
  `503` and has to come again, since it may have been sent before the stop. A notice that
  KyIdentity repeats within 20 minutes ends nothing if KyIdentity can't be asked then. The reason
  counts only when the notice names the account's own organization. `access_ended`, no reason
  or an unknown one signs the person out of everything as before, also during a pause.
  `sign_in_again` (a password change, or KyIdentity was restored from a backup) ends sessions and
  linked devices as expired, so no phone erases its copy. A signed KyPost request for a paused person gets
  `403 org_not_active`, not `404 no_user`. A SCIM `PUT` or `PATCH` that leaves out `active` no longer changes anyone's
  access; a `PUT` without it used to enable the account. A paused person's vaults stay charged
  to their storage. A poll of KyIdentity's organizations reads the list to its end before it
  counts as current. Accounts have a new status, `paused`;
  no schema change. **Update every KyDrive replica first and KyIdentity last. Before going back
  to an older KyDrive nobody may be paused** (`docs/PERMISSIONS.md`).
- **An upload that is saved while the database connection drops keeps its content.** On
  PostgreSQL the connection can end just as an upload is saved, as in a restart or a switch to
  another server. KyDrive now asks the database what became of it and answers with that. If it
  can't tell within 30 seconds, it keeps the content and answers 503 "The server can't tell yet
  whether this was saved. Check before you try again". This covers uploads by people, apps and
  guests, new documents, vaults and public links. An app that sends the last step of an upload
  again gets the file that was saved, for 24 hours after the save; KyPost gets it for 15 minutes,
  while the file is still in the person's KyPost folder.
  Content that nothing refers to is now cleaned up after 2 hours and 35 minutes instead of one hour.
  Drive schema 58 adds a table for these answers. During a rolling update, servers of the release
  before keep running and don't see it, but on PostgreSQL that release does not start again on the
  updated database. No configuration change.
- **A shared folder stays open for its other members after one account is erased.** The others
  check the folder's signed member history, so KyDrive keeps the erased account's ID and public
  key while a folder names it, and deletes the key with the last such folder. The encrypted
  recovery copy still goes at once. The audit entry says `vault_key=kept`. The next manager who
  opens the folder takes the erased account out before anything else gets a new key. Hosted only; no
  schema change. Stop every older replica before the first new one starts
  (`docs/DEPLOYMENT.md`).
- **`kydrive-server missing-files` finds files whose content is not in storage.** It only reads
  and can run beside the server. [Restore KyDrive](docs/RESTORE.md) says how to bring one back.
- **The file list of an encrypted workspace shows file sizes.** It showed a dash for every file.
  The browser works the size out from the signed version records it has already verified; the
  server sends nothing new.
- **The log and the audit table name a PostgreSQL error by its code alone, everywhere.** It
  reads `PostgreSQL error (SQLSTATE 23505)`; the error's own text, which can quote a stored value, is
  left out. This also holds for the errors on the Backup page. Other errors read as before. A
  command or a start that fails still prints the whole error.
- **Signing out everywhere ends service tokens.** When an account signs out its other sessions
  in KyIdentity, changes or resets its password there, or an administrator revokes its
  sessions, KyDrive now also revokes the service tokens the account made or renewed up to that
  second. A token counts from the moment its maker last signed in or confirmed it was them, at
  most five minutes before it was made, and its 90 days run from there. KyIdentity dates both
  that moment and the sign-out, so a wrong clock on KyDrive's server doesn't change which came
  first. A token from before this release was dated by KyDrive's own clock, so it ends with the
  next such sign-out, whenever it was made. Scripts that use them stop, and each needs a new token. An ordinary sign-out and other
  people's tokens are not affected. A service token or link approval that is under way at that
  moment is covered too: it is refused or ended. Workspace settings and the docs now list what
  ends a token. No schema or configuration change.
- **Signing out everywhere disconnects linked computers and phones.** When an account signs
  out its other sessions in KyIdentity, changes or resets its password there, or an
  administrator revokes its sessions, KyDrive now disconnects every computer and phone the
  account linked up to that second. A link counts from its approval, or from the sign-in or
  confirmation that the approval rested on. Nothing is wiped: files
  on a computer stay, and each device must be linked again. An ordinary sign-out still leaves devices connected. It takes
  effect with a KyIdentity release that sends the notice. No schema or configuration change.
- **The Settings menu opens on the first click.** The gear was visible for a moment before it
  worked, so a click right after a slow page load could do nothing.
- **A finished backup or restore drill always frees its lock at once.** A program the server
  started in the same moment could hold the lock a little longer, and a prune or repository
  check due then was skipped until after the next backup.
- **A KyIdentity outage is bridged for 24 hours, was one.** On a multi-tenant install,
  signed-in people, linked devices and service tokens keep working for 24 hours after
  KyIdentity's organizations were last read, then get 503 until a read succeeds; nobody is
  signed out and no linked computer removes files. Uploads go on too, up to the last storage
  ceiling KyIdentity gave, for 24 hours after it last answered a storage report; they stopped
  within about a minute. A lower or withdrawn ceiling already received holds, and after the 24
  hours an upload gets 503, no longer 413, and keeps what it sent. An organization at its
  ceiling gets 413, after at most a short 503 around a new report. A storage report batch that
  fails no longer holds up the organizations after it. A shared pool can be
  exceeded a little meanwhile, and a suspension made during the outage can be up to 24 hours
  late. A disabled account or suspended organization KyDrive has
  already read is refused at once. Deleting for good does not get the 24 hours: trash, version
  and vault retention and the purge of deleted workspaces, organizations and members need the
  organizations read within the last hour, so content of an organization suspended during an
  outage is kept. Right after an outage an upload that does not fit the first, old answer gets
  503 until the next one, not 413. A recorded time too far ahead, after the database clock was
  set back, counts as stale. No setting changes; do not deploy or roll back during an outage
  (docs/SUITE.md).
- **A wrong KyIdentity client secret no longer ends vault sign-ins.** When KyIdentity refuses
  KyDrive's own client at a token refresh (401 `invalid_client`), the sign-in keeps its tokens,
  the vault workspace check answers 503 with `Retry-After`, and the log names the problem once
  every 30 seconds at most. Once the secret is right the same sign-ins go on. This needs a
  KyIdentity that answers `invalid_client`; an older one answers `invalid_grant`, which still
  asks for a new sign-in. KyIdentity's own rate limit (429 `rate_limit_exceeded`) is handled the
  same way. When KyIdentity's database is briefly busy or away (503 `database_busy` or
  `temporarily_unavailable`), the sign-in is kept too and tries again after the wait KyIdentity
  asks for, 5 to 30 seconds; other sign-ins are not held up.
- **A server start that waits no longer holds up saves on PostgreSQL.** While one server or
  `migrate-postgres` waited for another to finish opening the database, PostgreSQL had to keep
  the records of all transactions finished in between; after about a thousand of them, saves
  could fail on every try until the wait ended. The wait, what a start writes while others
  wait for it, the `migrate-postgres` copy, the personal export's listing and the list of
  deleted vault items no longer keep those records. A drive or upload request that PostgreSQL
  still interrupts on every try is now answered 503 with `Retry-After` instead of 500, and can
  be sent again; the browser then offers Retry with the uploaded bytes kept. The log says
  `category=transaction_retries_exhausted`, for an alert. A PostgreSQL error behind a 503, an
  audit record that could not be written or an export cut off is logged by its code alone.
- **`migrate-postgres` runs an interrupted copy again.** When PostgreSQL ends the copy with a
  serialization failure or deadlock, which other work on the same server can cause, the whole
  copy is run again, up to 10 runs. A database error is no longer reported as rows that did not
  arrive intact, as a target that already has data or as a target in use; the message names the
  PostgreSQL error code. Each run checks the target again under its locks: settings or an
  organization that a running server wrote there now refuse the copy, where they were deleted.
- **A database error while reading a file no longer looks like lost access.** `GET
  /api/drive/files/{id}` and its download answered 403 for any failure; a store error is now
  500, and only a denied or missing file is 403. A linked computer treats a 403 as the file
  being gone and stops retrying its download, so a database fault could leave a file
  unsynced until the change feed named it again.
- **Background work per organization reads in pages.** Storage reports find their candidates
  with one grouped pass over the usage counters instead of one lookup per organization (on
  1,000 organizations, 63,086 shared buffers and 60–107 ms became about 495 and 8–13 ms), and
  freeze each page of up to 100 in one transaction instead of one per organization. A page
  never waits on an organization another write is using, and ends within a second whatever
  it waits for, its commit included: that organization is waited for on its own, for at most
  2 seconds and 5 seconds a call in all, and otherwise reported later. On PostgreSQL 17 and
  later the server also ends each of these transactions a little after its deadline
  (`transaction_timeout`), should the client's cancel not reach it. A call tries at most five
  pages; when that stops it, the next pass begins after the last organization it tried, so
  the organizations past it get their turn. Object
  sweeps read every organization's storage prefix 500 at a time instead of two queries per
  organization, and a single organization's prefix takes one query instead of two.
- **A bulk restore's fence write is retried on a serialization failure or deadlock**, as
  every other transaction is, instead of failing the restore after its copies were written.
  Its errors now name the PostgreSQL error code.
- **An unreadable installer ownership record is named in the log.** Drive requests that need
  administrator separation still fail closed on it; the server now logs an alert with the
  record's `server_settings` key, without its value, at most once a minute, so the operator
  knows which row to repair or remove.
- **A stale directory reading refuses access without ending sessions.** While a hosted cell
  cannot vouch for an organization (its directory reading is out of date, a restore replay is
  pending, or the restore fence does not let it serve), every request for that organization is
  answered 503 `{"code":"unavailable"}` with `Retry-After`: sessions, linked devices, service
  tokens, sign-in, staff password recovery, administrator routes, KyPost and any public link
  that would otherwise download (every other link stays a 404). Nothing is signed
  out, unlinked or revoked, and the idle limits of sessions and devices in use keep moving, so
  each works again once the reading is current. Files, uploads, shares and public links stay
  unavailable for the whole time. An organization or account that is really suspended,
  disabled or deleted is refused once the reading is current, and only then. The share page
  says a link is temporarily unavailable rather than gone. Sign-in, the administrator check
  and KyPost read the account and the hold together, so a hold that ends mid-request is still
  answered 503, not as a refusal. Password sign-in says anything about the account or the hold
  only once the password is proven; a wrong password is 401 `Invalid credentials` as before.
- **More store errors are answered as unavailable.** A store error while reading an account's
  organization, its installer record, the guest-link policy, the KyPost peer or a row count
  now answers 503 rather than a refusal.
- **An organization purge also deletes its vault usage rows.** The per-organization and
  per-member vault charges (`drive_vault_usage`) are now removed in the purge's final
  transaction. Every purge pass also deletes, in batches, any left by an earlier release or by
  an older replica during a rolling deploy, and completion leases and waiters an hour past
  their expiry. Usage still survives vault deletion. A test now fails when a table holding organization rows is
  neither purged, nor deleted with a purged row by `ON DELETE CASCADE`, nor listed as kept on
  purpose.
- **A malformed restore fence stops a multi-tenant cell.** The fence must be exactly
  `<holder> <expires> held|imported`, compared byte for byte whatever the collation of the
  settings column. A multi-tenant server refuses to start on one that is
  not, with the setting's name and what to do, and a running one stops serving every
  organization when such a value appears. A fence that cannot be read for a database error
  asks to try again and check the database. Single-tenant startup is unchanged.
- **A database outage no longer signs anyone out.** When the store cannot check a session,
  device token or service token, KyDrive answers 503 `{"code":"unavailable"}` with
  `Retry-After: 5` instead of 401 or `authenticated: false`; only a missing, expired or revoked
  credential gets 401. The web app keeps its session and cached keyring key on a 503 and
  offers a retry. A sign-out the server could not record answers 503 and keeps the session
  cookies, so retrying really signs out; the page says the sign-out is not done.
  `/api/auth/me` also answers 503 when the account's preferences or organization cannot be
  read, rather than a signed-in answer without the keyring scope, and redeeming a device code
  answers 503 with no token when the store fails, rather than 400.
- **A signed-in drive listing takes two database connections, not seven or eight.** Session
  authentication reads the session, the account and whether it may sign in in one statement,
  with nothing cached, so revocation, disabled accounts and org changes still refuse the next
  request. The installer-administrator check is read in the same statement. Workspace, file and
  folder listings authorize and read in one read transaction. Measured on PostgreSQL:
  `GET /api/drive/workspaces` 7 → 2, a workspace's files or folders 8 → 2.
- **Replica locks no longer use request connections.** In multi-tenant PostgreSQL the
  `scheduled-worker` and `backup-run` sessions come from a pool of their own: two of
  `KY_DB_MAX_OPEN_CONNS`, the rest serving requests, so a replica still opens at most
  `KY_DB_MAX_OPEN_CONNS`. Multi-tenant mode now refuses to start with
  `KY_DB_MAX_OPEN_CONNS` below 4.
- **A stalled PostgreSQL connection attempt no longer stalls a replica.** Every attempt gives up
  after 5 seconds unless the DSN sets `connect_timeout`. Before, an attempt a database router
  accepted and never answered held the pool's waiting slots until TCP gave up, minutes later.

- **Limiter keys are stored as rotating hashes.** Every per-address rate-limit key (and the
  per-account sign-in window's client part) is now an `iphash` bucket token: a keyed hash of
  the IPv4 address or IPv6 /64 under an in-memory key that rotates every 24 hours. No limiter
  window holds a client address, in memory or in `shared_windows`. IPv6 clients now share one
  window per /64 on every per-address limit. Migration 23 purges the windows earlier versions
  keyed on a raw address; they start again empty. In multi-tenant PostgreSQL each replica
  hashes under its own key, so per-address windows bind per replica. Password guesses there
  (sign-in, step-up and a password change's current password) also meet a new shared window
  keyed on the account alone, 20 per 15 minutes across every client and replica, so spreading
  guesses over replicas gains nothing. It slows guessing and never locks out: once that window,
  or the address's own window of 10, is spent, each attempt needs `proof_token`, a single-use proof-of-work
  solution at ten times the CAPTCHA difficulty. Without one, the attempt is answered
  `403 proof_required` with the challenge to solve. The right password with a proof still signs
  in from anywhere, and a correct password never resets the window. Single-process installs are
  unchanged.
- **Every page ends with the same legal footer.** Sign-in, the hosted sign-in notice, password
  replacement, computer linking and the guest and share pages now end with the footer the
  signed-in app has. The old one-line `.ky-auth-legal` brand line on sign-in is gone. In the
  hosted build that footer is EULA · Privacy Policy, then "Krotri, built on Ky Technologies.",
  then the "Code not verified" notice, now on every page rather than only on encrypted views.
  The self-hosted build shows the operator line, and the notice only on encrypted views and the
  share page as before. UI only; no API, schema or configuration change.
- **A vault upload's file lands in its folder sooner, and leaving the page while it saves asks
  first.** A new file's item is placed in the same hold of the vault's Web Lock as its version,
  right after the check that published the version, which also serves as the item's first check
  (a write in a later hold checks again). The last chunk is sent while the completion's first
  check runs. The seen-heads token hash is kept for the page's checks, and the record pin
  report is no longer awaited (its counter is still saved first under the record lock). The
  order holds: anchor first, the seen-heads record publishes the version before the item is
  sent. At 100 ms per round trip the item lands at 4.2 s instead of 6.6 s, 2.3 s after the version
  instead of 4.3 s, in 53 requests instead of 68 (`web/browser/vault-timing.spec.mjs`). While a write
  or an upload is under way the drive says "Still saving" and `beforeunload` asks before a reload.
- **The seen-heads generation floor also rises from a reset or discard gap** (KyIdentity #473
  §7.5 steps 3 and 4): a device with no record pin that may start the next log stores the
  served generation before it sends the start, so a start that gets no answer still keeps it.
  `vaulttest`: scenario `discard/unanswered-start-keeps-the-generation`, and `Check` compares
  the stored generation floor with the rest of the stored state.
- **Owners can recover from the account's cancellation cap** (docs/VAULT-INTEGRATION.md
  "Recovering from the account cap"): at the cap the vault page offers Reset device record….
  The browser signs a reset that keeps the account's vault key, and KyIdentity's
  `/seen-heads-reset` page sends it after the owner's own sign-in and step-up (KyIdentity
  `keep_key`). New `vaultclient.SeenOpMessage`/`SeenResetOp` and the WASM `seenOp` `reset`.
- **"Nothing earlier to compare with" is asked until the user chooses Open**: the browser keeps
  the reduced state per workspace, so Cancel, a reload, a crash or a workspace switch no longer
  clears it.
- **Capacity for shared office addresses on sign-on starts.** The email routing step (`POST /api/sso/route`) and the hosted keyring start (`POST /api/sso/kysignon/start`) were capped at 20 a minute per address, so an office behind one NAT address was refused on a sign-in wave. Both now use `KY_RATE_LIMIT_SSO_START_PER_MINUTE` (default 300 a minute per address, IPv6 grouped by /64); office networks keep their shared budget on top. These starts only redirect to KyIdentity, which checks and throttles credentials, and store nothing on the server (the flow is in the caller's cookies). The count is kept in memory per server process under a keyed hash of the address that rotates every 24 hours, never in the shared database. Password sign-in, step-up, password change and the keyring-binding claim keep their limits. At the default the replica configuration fingerprint is unchanged.

- **No workspace opens against a KyIdentity without the cancellation reserve** (rollback
  protection spec §4.2; docs/VAULT-INTEGRATION.md "A full record and a cancellation"): such a
  KyIdentity would refuse the claim, leaving a cancellation on the cancelling device only, so
  another device could accept the cancelled write once space is freed. The device reads the
  tiers from KyIdentity's seen-heads reads (`reserve`) and otherwise refuses with
  `reserve_missing` (`NO_RESERVE_CONFIG`, for the administrator). Deploy KyIdentity first.
  Evidence published after the feed is refused now falls back to the vault's hold past a cap,
  as at cancel time. `vaulttest`: `Transport.SeenHeads` returns `reserve`, `SeenServed` gains
  `NoReserve`, a zero `SeenQuota` reserve is a spent one (409), outcome `reserve_missing`;
  scenarios `full/without-the-reserve-no-device-opens` and
  `evidence/pending-past-the-cap-holds-the-vault`, and
  `full/without-the-reserve-the-cancelling-device-stays-held` is renamed
  `full/reserve-spent-the-cancelling-device-stays-held`.

- **A full record still learns of a cancellation** (rollback protection spec §4.4;
  docs/VAULT-INTEGRATION.md "A full record and a cancellation"): when KyIdentity answers
  `409 seen_heads_full` to an append recording a cancellation, the device claims KyIdentity's
  cancellation reserve, first for the evidence alone (or the vault's hold past a cap), then for
  one entry holding every vault (its own at the head it verified), so another device refuses the cancelled
  write after space is freed. A KyIdentity without the reserve refuses the claim and the device
  stays held as before. `vaulttest`: `Transport.PutSeen` takes the reserve tier
  (`ReserveEvidence`, `ReserveHold`), `SeenQuota` gains `Reserve` and `HoldReserve`, `Want`
  gains `Reserved`, `ServedTransport.HeadEntry` reads the head entry; scenarios
  `full/reserve-records-the-evidence-two-devices` and
  `full/past-the-evidence-reserve-every-vault-is-held`, and
  `full/cancellation-evidence-held-until-space` is renamed
  `full/without-the-reserve-the-cancelling-device-stays-held`. The web client sends the claim as
  `reserve`, signed as the append's fifth field. The read-only messages after a vault's cap say
  the reseed works once per account (`RESEED_ONCE`).

- **One seen-heads token refresh per sign-in across replicas** (pairs with KyIdentity #472,
  which turns on refresh tokens for hosted `kydrive` with no reuse grace window): the relay's
  refresh runs under `drive.Store.RefreshLoginTokens`, a per-sign-in lock in the shared database
  (PostgreSQL a session-level `pg_advisory_lock` under `lock_timeout`; SQLite an in-process
  lock), rereads the tokens under it and uses a pair another replica stored. A request waits at
  most 15 s for the lock (then 503 `Retry-After: 1`) and KyIdentity at most 10 s. Before the
  refresh token is presented, a claim is committed on the row (migration 22,
  `sessions.identity_refresh_state = 'in_flight'` with an attempt number and time); a refused
  claim refreshes nothing (503). The result and the cleared claim are stored in one write,
  retried under the lock. A claim never completed (the store refused the result, or the replica
  crashed or lost its connection) ends the sign-in on every replica, with no timeout.
  KyIdentity's `invalid_grant`, or a failure that may have spent the token, marks the sign-in
  (`sessions.identity_tokens = 'reauth'`). Any answer from the token endpoint (429 and 4xx
  OAuth errors included) counts as possibly spent; only a refresh whose request was never sent
  (discovery failed, or net/http's trace shows no connection was made) releases the claim.
  Either way the token route and relay answer 403
  `{"code":"sign_in_again"}` and never present that token again, and the web client holds the
  vault and shows Sign in again instead of an error; a new sign-in works as usual. Nothing about
  a sign-in is kept in memory. Before, two replicas could refresh one sign-in at once, and
  KyIdentity revoked the family. **Deploy step:** an older replica ignores claims, so deploy
  this release with one replica or the `Recreate` strategy, never side by side with an older
  one (docs/DEPLOYMENT.md).

- **A cancellation the record cannot take holds the vault on every device** (rollback protection
  spec §4.4; docs/VAULT-INTEGRATION.md "Record caps"): past an evidence cap or a full cancelled
  list, the device records the vault's hold (`SeenSlot.Held`, one byte per slot) instead of the
  head alone. `CheckFeed` refuses any feed but the held head (`ErrFeedPastHold`), and the floor
  rule keeps the hold, its feed head, epoch and Via in every later entry; only the reseed or the
  record reset (K1 to K4) ends it. Version 2 entries gain the byte, so the largest entry is
  455,752 bytes counted and two full logs 468,513,056. `vaulttest`: outcomes `vault_held` and
  `past_hold`, scenarios `evidence/held-at-the-cap-two-devices` and
  `evidence/held-at-the-cap-cleared-profile`.

- **Vault record caps at the owner's option C; a full record holds the vault** (rollback
  protection spec §4.2, §4.4; docs/VAULT-INTEGRATION.md "Record caps"): `MaxSeenVaults` goes from
  4096 to 256 (slot buckets 16, 64 and 256), `MaxSeenEvidence` from 12288 to 5632 (evidence
  buckets 64, 256, 1024, 4096 and 5632); `MaxSeenVaultEvidence` and `MaxCancelled` stay 4096. Two
  full logs at the largest buckets are 468,513,056 bytes, under KyIdentity's 512 MiB quota.
  Entries at the removed buckets (1024 or 4096 slots, 12288 items) no longer decode; no record
  was written outside tests. New `ErrTooManyVaults` (the 257th vault is refused before it is
  created and never opens), `ErrAccountTooManyCancelled` (an `ErrTooManyCancelled` past the
  account's lifetime cap, which a reseed does not clear) and `vaultclient.Limits`, which the
  WebAssembly serves as `seenLimits`. `vaulttest`: outcomes `too_many_vaults`,
  `account_too_many_cancelled` and `record_full` (KyIdentity's `409 seen_heads_full`, `PutFull`);
  `SeenServed.Quota` models KyIdentity's retained bytes with an older log a stale pin keeps;
  `Reference.Usage` (WebAssembly `rollbackUsage`) reads the record before a vault is created;
  `LargestRecord` is the cost fixture. New scenarios `vaults/…`, `full/…`,
  `evidence/account-cap-survives-a-reseed`, `cancelled/held-vault-reads-check-the-feed-and-record`
  and `launch/cost/largest-record`. The web conformance run reads every listed file after each
  open, and `TestWebSeenCost` holds an open of the largest record to 500 ms and 200 MB in Chromium.

- **Vault cancellation caps raised; refused writes always leave evidence** (rollback protection
  spec §4.2, §4.4): `vaultclient.MaxCancelled` and `MaxSeenVaultEvidence` go from 256 to 4096
  and `MaxSeenEvidence` from 4096 to 12288, with a new 12288-item evidence bucket. The largest
  seen-heads entry is 1.91 MB as base64, under KyIdentity's 2 MiB. Every write KyDrive refuses
  (a 409 included) is cancelled and published as evidence, as before: a feed position another
  entry took is not proof the write can never land. `ErrTooManyCancelled` and
  `ErrCancelledDamaged` now name the recovery step. Without `identity_origin` the web client
  refuses every vault with an administrator-facing configuration error (`NO_RECORD_CONFIG`). New
  conformance scenarios: `evidence/refused-write-replayed-after-a-rewind` and its control;
  `cancelled/257th-…` and `evidence/257th-…` are renamed `…/past-the-cap-…`.

- **Vault rollback protection, launch configuration and shared cancellation evidence** (rollback
  protection spec, 18 Dec revision, row 2b): seen-heads entries move to encoding version 2 with
  a padded cancellation-evidence section (version 1 entries are refused). `SeenRecord.Append`
  and `StartSeen` take evidence to add, `Rotate` and rollovers carry it, `CheckSeenFloors` keeps
  it, and `FeedCheck.Evidence` makes `CheckFeed` refuse a feed holding a head or entry another
  device of the account cancelled (`ErrFeedCancelledElsewhere`). `SeenEntrySize` takes the
  slot and evidence buckets. `SeenRead.Launch` verifies the record without a seen-heads witness;
  `SeenRecord.Witnessed` says which. The conformance suite runs every scenario without the
  witness too, keeps the vault closed whenever the record cannot be read (no equal-pin
  exception), and gains a second device, evidence publishing before an intent is deleted, and
  a joint KyDrive and feed-witness rollback during a record outage. Fixtures are version 3.

- **Vault rollback protection in the web client** (rollback protection spec §4.4, §5): the web
  client opens and writes encrypted workspaces through the conformance suite's reference device,
  compiled into the vault WebAssembly and storing in the page's `localStorage`
  (`kyDriveVaultAsync`: `rollbackOpen`, `rollbackRestore`; `intentCreate`, `seenSign`, `seenOp`).
  Every check and write holds the vault's Web Lock; browsers without Web Locks do not open
  encrypted files. Each feed write stores its intent first and carries `KyDrive-Vault-Intent`.
  New: the lifetime cancelled list, per-device acknowledgements of a restored copy, a "Not yet
  recorded for your other devices" marker, Accept the restored copy only with an operator notice,
  and Discard newer changes… behind the typed workspace name. New settings
  `KYDRIVE_VAULT_SEEN_WITNESS_KEY` and `KYDRIVE_VAULT_SEEN_WITNESS_URL` with the relay
  `GET`/`POST /api/vault-seen-witness/{log}`, both optional; `GET /api/vault/config` adds
  `deployment`, `notice_keys`, `identity_origin` (with KySignOn) and `seen_witness_key` (with the
  seen-heads witness), and the page now passes them to the vault client. The seen-heads record is
  read through KyDrive's relay (`/api/vault-seen-heads`): KyDrive keeps each SSO sign-in's
  KyIdentity tokens sealed in the new `sessions.identity_tokens` column (migration 21), refreshes
  them, and attaches the access token; the page signs over its hash. Without KySignOn the web
  vault stays closed.
  `vaulttest` adds `Config.Recovery`, `Result.Session`/`Tree`, `RestartByLink`, `OpenAcknowledging`; with no
  seen-heads witness key the suite runs row 2b's launch mode (record read live, no witness). The web vault's old browser-side feed check and
  restored-copy flow are removed.
- **Vault rollback-protection conformance suite** (rollback protection spec §8):
  `pkg/vaultclient/vaulttest` holds table-driven scenarios for tree and file rollback, forks, a
  stale, forked, gapped or floor-dropping seen-heads record, rollover, publish before display
  (lost PUT responses, 412s, outages, a stalled witness), per-device acknowledgements, restore
  notices with signed restarts, epoch caps, the write-intent lifecycle and the cancelled list.
  Clients plug in their storage and request layer; `pkg/vaultclient` passes through an
  in-memory adapter. `cmd/vault-conformance` exports the fixtures as JSON.
  `SettleIntent` now refuses a feed that already holds a write it is recording as cancelled
  (`ErrFeedCancelledSaved`). `pkg/vaultclient` adds `Tree.Holds`, `DecodeIntent` (bounded by
  `MaxIntentBytes`), `WriteIntent.Encode` and the sentinel errors
  `ErrIntentDamaged`, `ErrRestoreNotCovered`, `ErrRestoreNotice` and `ErrRestoreEpochCap`
  (same messages as before); `internal/vault` exports `SignCheckpoint`.
- **Vault divergence self-check** (rollback protection spec §6.2): drive schema 56. A job every
  10 minutes compares each vault's feed with the feed witness, using public data only (no member
  keys). A witness head past KyDrive's or forked from it, a past epoch's checkpoint the witness
  lost, or a witness that knows any epoch in the restart cap's window after KyDrive's counts as
  divergent. E+1 is probed every sweep. The whole window (to E+64) is granted to up to 512 vaults
  a sweep, fenced vaults first, oldest probe first, so every fenced vault's window is probed
  within a bounded number of sweeps; a sweep that missed a fenced vault's window or had any check
  error is `incomplete`. Each sweep has an 8-minute deadline and 5-second witness requests. Only the four
  approved series are kept (divergent, restore marked, check errors, completion time), in
  `drive_vault_selfcheck`, which the fleet monitor reads through the scrape role in
  `docs/fleet-monitor/kydrive-vault-selfcheck.sql`; only a complete sweep moves the completion
  time. The log carries the same four values with the sweep's duration, and count-free
  `[VAULT] ALERT self-check:` lines. Without `KYDRIVE_VAULT_WITNESS_URL` each pass records
  `not_checked` and alerts. New `KYDRIVE_VAULT_WITNESS_PINS` pins the witness TLS key for the
  server's own witness reads, which now require TLS 1.3; **the hosted build with vault keys
  refuses to start without it and an https witness URL, whatever `KY_ENV` says**. Pins need an
  https witness URL in every build.
- **Vault restore notices on the server** (rollback protection spec §5): drive schema 55 stores
  operator restore notices and a restart report outbox. `POST /api/vaults/{id}/feed/restart`
  now takes only v2 restarts, enforces 64 epochs per restart and 256 per vault, and accepts a
  noticed restart only when its stored notice matches exactly (`vault.VerifyRestoreNotice`).
  `GET /api/vaults/{id}/notices` serves notices to members. Restart reports go to the fleet
  monitor's event log at least once, as an advisory trail (startup warns without its URL), with
  a keyed org tag instead of the org ID (`KYDRIVE_VAULT_RESTART_REPORT_KEY_FILE`, optional). New `kydrive-server vault
  restore-notices list|sign|load` operator command; new settings `KYDRIVE_VAULT_DEPLOYMENT`,
  `KYDRIVE_VAULT_RESTORE_KEYS`, `KYDRIVE_VAULT_RESTART_REPORT_URL` and
  `KYDRIVE_VAULT_RESTART_REPORT_TOKEN_FILE` (`docs/VAULT-INTEGRATION.md`).
- **Vault rollback protection, client protocol** (`docs/superpowers/specs/2026-12-17-vault-rollback-protection-design.md`
  §4–§5): `pkg/vaultclient` checks several floors per vault (`FeedCheck.Pins`, the seen-heads
  record slot, `HistoryInput.Pins`) and refuses a fork (`ErrFeedForked`); adds the seen-heads
  record entry, its read rule and writer; and signs restarts as `FeedRestart` v2 with a restore
  notice digest (or none, the discard path), with the epoch chosen above every floor and capped
  at 64 per restart and 256 per vault; keeps a per-device cancelled list of writes KyDrive
  cancelled (`SettleIntent`, `FeedCheck.Cancelled`) and refuses a feed that saved one anyway.
  `internal/vault` adds `RestoreNotice` (bound to org and vault) and its checks.
  The web vault keeps its current flow (`treeRestart` passes the pin as the only floor); the
  server-side notice checks, KyIdentity storage and the web flow follow in separate changes.
- **Vault writes can carry a write intent.** Tree statements, versions and upload completions
  take an optional signed `KyDrive-Vault-Intent` header (`{id, base}`, the ID starting with its
  creation time): KyDrive commits the write only on that feed head, within 24 hours of the ID's
  time, and records the head it produced. `POST
  /api/vaults/{id}/intents/{intent}/cancel` answers that head, or records the intent cancelled so
  a delayed write carrying it is refused (409); an unknown intent older than 30 days answers
  `expired`. Outcomes are kept 30 days (plus a margin) from the intent's time, past any write's 24-hour window. Drive schema 54 adds
  `drive_vault_intents`. Writes without the header are unchanged; the web client adopts it
  separately (rollback spec `2026-12-17-vault-rollback-protection-design.md`, §4.4).
- **A restored cell serves no customer org until it has replayed KyIdentity's erasure and org feeds to their head**, however long they are (`restore_replay`, set by the restore's cursor reset). Routine polls of a live cell are unchanged: one read per feed, freshness renewed each poll.
- **Hosted builds run `bulk-restore` only with `KYDRIVE_HOSTED_BULK_RESTORE=on`** (off by default).
- **Hosted org purge completes under the hosted bucket policy (#303).**
  - The hosted app key may not delete object versions. An org purge now hides the org's objects with delete markers, and the bucket's 35-day lifecycle erases them.
  - A storage failure no longer holds back the purge: the org's rows and key still go, and later passes retry the objects.
  - New `GET /api/drive/erasure-status?org=` or `?subject=` (platform staff) reports `done` and `storage_erasure_due_at`, a lifecycle estimate.
  - A member erasure records its blobs and is dated only once each is confirmed hidden after the write fence, and an orphan sweep has covered the fence.
  - An org purge is dated only once a hide after the write fence finds no current object under its prefix; until then every pass hides it again.
  - On multi-tenant deployments, blob writes now refuse (408) once their request is more than 2 hours old, and must finish 30 minutes after that at the latest. Single-tenant installs keep unlimited single-request uploads.
  - An S3 publish's deadline now scales with size: 30 minutes plus the size at 4 MiB/s.
  - Upload chunks (file, vault and public-link uploads) are fenced like blobs.
  - A member erasure also removes and confirms the member's upload staging before it is dated.
  - Every S3 publish is recorded before it is sent and cleared once confirmed; a database error refuses or fails it. Failed, timed-out or interrupted publishes stay recorded, are hidden before any date in their org and rechecked; an object that reappears withdraws the dates it affects and raises an alert (log, `kydrive_storage_reappeared`, platform event).
  - `erasure-status` adds `storage_erasure_due_basis: "conditional_lifecycle_estimate"` beside every date.
  - `bulk-restore` needs the cell's live PostgreSQL primary (`KY_RESTORE_LEDGER_DSN`; a standby or another cell's database is refused). It applies its erasures and org deletions to the opened capsule before writing anything, and again whenever they change during the restore. It holds an erasure fence on the live cell from before its first ledger read through the import (`migrate-postgres` needs the same `KY_RESTORE_LEDGER_DSN`): the live cell records no member erasure meanwhile, leaving it for the restored cell, blocks an org deleted meanwhile at once (deferring only its purge), and once superseded serves no org and refuses to start, and a lapsed lease aborts the restore and hides its copies. It journals every S3 write until the repoint that references it commits (recording the blob done in the same transaction), hides any unreferenced copy before it succeeds, and repoints exactly the rows it read, under a write lock.
  - `bulk-restore` no longer removes delete markers or writes a name the drive uses. It seals each pinned version again under a fresh name and repoints the opened database, skipping and reporting a blob whose references changed. It uses no conditional write.
  - The restore drill now reads one pinned blob back whole. It still writes nothing.
  - The deposit's versioning check now probes with one object, because the hosted key may not read the bucket's versioning setting.
  - Schema 53 adds `storage_erasure_due` to `drive_orgs` and `drive_erasures`, `purged_at` to `drive_orgs`, `erased_at` to `drive_erasures`, and the tables `drive_erasure_blobs`, `drive_erasure_staging` and `drive_unresolved_writes`.
- **Vendor ky-ui 0.21.2 (`9e9bb972`):** the app rail's shared app marks add Vault and Billing.
- **Vault files and versions can no longer be rolled back silently.** The vault feed (tree
  statements, version manifests) is now a witnessed hash chain: devices forward KyDrive's feed
  receipts to the witness (`GET /api/vaults/{id}/feed/receipts`), pin the newest feed head per
  vault and refuse an older feed. After a restore from a backup that lost feed entries, members
  see "These files are older than before" until a manager accepts the restored copy
  (`POST /api/vaults/{id}/feed/restart`); a restored vault takes no new files or versions until
  then, or until a device shows the witness agrees (`POST /api/vaults/{id}/feed/confirm`). Drive
  schema 52 adds the feed rows' links (filled for existing vaults) and the restore fence. Deploy the server and web bundle together; native clients need the
  same checks before they are protected (`docs/superpowers/specs/2026-12-06-vault-witness-rollback.md`).
- **Hosted web Drive wipes a browser revoked with a wipe.** On 401 `device_revoked` with `wipe:true`, a hosted
  (keyring) browser forgets its vault device key, envelope, pending recovery, pins, verified marks, vault heads
  and archived keys, locks the encryption module, stops any upload batch, resets the folder path and closes open dialogs
  (the public-link dialog included), then says it was removed. The account stays wiped until the page
  reloads: a remount or a sign-out and sign-in on the same page links nothing. It never relinks;
  a later approved link restores the key from the keyring. `device_wipe_pending` and self-hosted browsers
  keep their local state.
- **Hosted web Drive links a stale browser again.** When the server no longer knows a hosted
  browser's linked device or revoked it without a wipe (401 `Invalid device credential`, `device_key_required`
  or `device_revoked` with `wipe:false`, for example after a rebuilt server, device expiry or sign-out), the
  encrypted drive links the browser again once per page through the
  PKCE approval with step-up and restores its key from the keyring, instead of stopping on "Invalid device
  credential". When the server holds no key it makes a new one and archives the old local key under
  `kydrive-vault-archive:<user>:<ms>`; the old key is never deleted unless the server's copy restored and the new key is stored. A revoked
  or wiped device at unlock shows its message instead of starting a sign-in. `device_revoked` with `wipe:true`, `device_wipe_pending` and self-hosted passphrase browsers never relink,
  apart from clearer messages.
- **Hosted session and device lifetime ceilings, `vault-browser` SSO logout binding, and service token renewal.**
  KyIdentity back-channel logout takes effect for matching browser sessions as soon as
  KyDrive records the logout. Session IDs are scoped to the verified organization.
  Migration 19 changes the SID fence key, so upgrade all replicas together.
  In hosted multi-tenant mode (`KYDRIVE_TENANCY=multi`; single-tenant/self-hosted installs keep
  existing lifetimes unchanged):
  - Web `ky_session` cookies are capped at 24 h absolute / 8 h sliding idle (5-minute touch
    granularity, migration 19 `sessions.hard_expires_at` / `last_active_at`, cookie `Expires` ≤ 24 h;
    export-only sessions keep their 1 h absolute cap).
  - `vault-browser` `kyd_` devices are capped at 8 h sliding idle / 24 h absolute (never past the
    approving SSO session's hard cap) and bound to their approving session and SSO `sid`/`iat`
    (drive schema 50, which revokes pre-upgrade unbound `vault-browser` devices and deletes unbound
    pending codes), so web sign-out and KyIdentity back-channel logout (`sid` or `sub`) revoke
    them and delete pending codes, with post-commit fence checks closing read-committed races.
  - Native `kyd_` devices (`windows`/`macos`/`linux`/`android`/`ios`) are capped at 14 d sliding
    idle / 30 d absolute.
  - Workspace service tokens stay capped at 90 d absolute (drive schema 50 clamps any out-of-range
    unrevoked rows), return a visible 401 `service_token_expired` reason when expired, and gain
    listing (`GET /api/drive/workspaces/{id}/tokens`), step-up-gated renewal/rotation
    (`POST /api/drive/tokens/{id}/renew`), and a Workspace settings panel showing expiry and Renew/Revoke.
- Krotri Drive shows the shared bird above the app name and session status during sign-in and a still image for reduced motion.

- **A wipe and a device approval each take a step-up of their own, used once; a revoke never
  waits for one.** `DELETE /api/devices/{id}` always revokes. If the revoke should wipe (`wipe=true`,
  or the policy default or lock) and the session holds no step-up for that device, the device is
  revoked without a wipe and the answer is `{"wipe":false,"wipe_pending":true}`; the wipe is queued
  (`GET /api/devices/pending-wipes`) and `POST /api/devices/{id}/wipe` confirms it, once the user
  has stepped up for `wipe:<id>`, for a device revoked in the last 30 days. While a wipe is queued,
  the revoked device gets `401 {"error":"device_wipe_pending"}` instead of final `device_revoked`
  with `wipe:false`, so clients retain their credential and retry until confirmation delivers
  `401 {"error":"device_revoked","wipe":true}`. The step-up for a wipe
  or for `POST /api/devices/approve` (which can enrol a first vault key) is proved for that action
  alone and spent by it: `POST /api/auth/step-up` and `/api/sso/kysignon/login?step_up=1` take an
  `action` (`approve`, `wipe:<id>`, or none for the general step-up), and a `step_up_required`
  answer names the `action` it wants. Service tokens, guest and public links, phone codes and the
  backup routes keep the general five-minute step-up. A password sign-in still opens only the
  general one, so the first device approval after sign-in asks again. Database migration 18 adds
  the session columns.
- **A hosted step-up needs a second factor through KyIdentity; a self-hosted one does not.** The
  SSO step-up always sends `max_age=0`. A multi-tenant install also sends
  `acr_values=urn:kysignon:acr:mfa` and accepts the return only if the ID token's `acr`/`amr` show
  a password plus an OTP, push or WebAuthn factor, or a passkey (never a recovery code), and
  `POST /api/auth/step-up` refuses password step-ups (`403 step_up_mfa_required`), so hosted
  break-glass local administrators cannot approve devices or confirm remote wipes. Spending a
  bound step-up checks the five-minute freshness window atomically in the database update. A
  single-tenant install keeps password step-ups and sends and requires no SSO factor, as before,
  so self-hosted users without a second factor keep every step-up.
- **Configured CryptPad origins are admitted to the release CSP.** Setting both
  `KYDRIVE_CRYPTPAD_ORIGIN` and `KYDRIVE_CRYPTPAD_SANDBOX_ORIGIN` (distinct canonical HTTPS origins
  separate from `KY_APP_URL`, requiring vault keys; loopback HTTP in development only; no wildcards)
  normalizes each host to compressed lowercase IPv6, dotted-quad IPv4 or IDNA Lookup ASCII
  (refusing non-canonical numeric IPv4 spellings) before comparing origins and emitting CSP, and
  adds only those exact two canonical origins to `frame-src` and `connect-src` on non-guest API
  responses and the main app document. Unconfigured installs keep the exact existing CSP,
  guest/public routes and `/whiteboard.html` never widen, and malformed or partial origin settings
  are refused at startup.
- **Vendor ky-ui 0.21.1 (`18235c80`):** adds shared `account.js` (`accountName`, `storageMeter`, `formatBytes`) and `.ky-storage` styles, puts each sentence of the update notice on its own line (`update.js` + `shell.css`), updates `keyring.js` with lone-surrogate rejection and optional memory-only handoffs (`persistKek: false`), and drops the redundant local legal-footer CSS shim now supplied by `shell.css`.

- **Hosted sign-in carries the suite keyring, so Drive asks for no passphrase and no recovery key.**
  A hosted (multi-tenant) browser POSTs its X-Wing `keyring_pk` to `POST /api/sso/kysignon/start`
  (a GET start with `keyring_pk` is 400), checks the returned authorize URL, and returns from
  KyIdentity with `#kh=` in the address bar. The callback records a single-use, 60-second binding
  on the session (migration 17) and redirects without a fragment; `POST /api/auth/sso/keyring-binding`
  claims it once (404 on replay or expiry, 10 a minute per session). The flow cookies of a
  `keyring_pk` flow live ten minutes. The vault key is sealed under a random secret that only a
  `keyring/1` envelope under the keyring key holds, and the recovery identity travels as a
  `keyring_envelope` field of `POST /api/vault-recovery` (drive schema 49, stored beside the copy,
  returned by GET). `POST /api/devices/approve` skips step-up for one `vault-browser` link, once,
  within 60 seconds of a claimed binding whose ID-token `keyring_handoff.delivered` is true; no
  other step-up route and no other platform is affected, and `StepUpAt` is untouched. With no key
  from KyIdentity a hosted member stays on a locked screen and nothing is written. Self-hosted
  installs keep the passphrase and recovery-key screens. `/api/settings` adds `keyring_issuer` and
  `/api/auth/me` adds `keyring_scope` on a hosted install.

- **Every signed-in page ends with the legal footer.** `LegalFooter` renders the ky-ui
  `.ky-legal-footer` (Krotri builds: EULA and Privacy Policy links; every build: the operator
  line) as the last child of `.ky-content`, at the bottom of the main column when the page is
  short and after the content when it is long. The sidebar keeps the full height.

- **The vault witness refuses a rolled-back database, and devices refuse a rolled-back
  vault.** `vault-witness` now requires `-marker-file` (outside `-state-dir` and its backups)
  and refuses to start on a database older than the marker, or without one, until the
  operator runs `-restore`. Upgrade an existing witness by running its flags with `-restore`
  once. `pkg/vaultclient` takes `HistoryInput.Pin` (from `Session.Head`) and refuses a history
  shorter than, or forked from, it; a nil pin now needs `FirstOpen: true`, and a `Session`
  never reopens a vault below the head it opened. The web vault and the separate-origin
  browser vault keep one pin per vault. The marker's directory must be owner-only, one
  process holds it locked, and it belongs on a separate volume (a warning when it shares the
  state's filesystem). A `-restore` that may have lost heads stamps checkpoints
  (`restored_ms`, also kept monotonic in the marker); `-initialize -restored` stamps a
  replacement witness when key rotation coincides with a capsule restore. After a capsule
  restore KyDrive then lets only a manager stage past the witness's head or reopen the vault
  with `confirm_head` (`Session.ConfirmReplay`, drive schema 48). The restore procedure is in
  `docs/VAULT-INTEGRATION.md` ("Witness rollback and restore").
- **The Krotri operator line is now "Krotri, built on Ky Technologies."** (ky-ui 0.19.1; Krotri is a registered
  D/B/A). The Krotri build's sign-in and About line no longer names busnes.app LLC; the Ky
  build keeps "Built on Ky Technologies.".
- **Uploads finish on slow links.** The web app sends a small first chunk and sizes each
  next one to about 15 seconds of the measured upload rate (at most 32 MiB), so a chunk ends
  inside a 60-second proxy timeout even at about 22 KB/s. A chunk cut off by a timeout or
  answered 408/502/503/504 is resent smaller from what the server already holds, and Retry
  resumes the same way.
- **Backup key, pairing and export need a step-up.** Pinning the recovery key, pairing
  KyRecovery and downloading a capsule now need the administrator to have confirmed it's them
  in the last five minutes (password, or KyIdentity sign-in again), like linking a computer.
  The Backup page asks when the server does.
- **Self-hosted builds are KyDrive again; a Krotri Drive build is one build argument away (ky-launch#11).** ky-ui 0.19.0 is vendored. Every public build and image shows KyDrive, KyPost and KyIdentity with the Busnes themes and "Built on Ky Technologies.". Building with `KY_BRAND=krotri` (Docker: `--build-arg KY_BRAND=krotri`) gives the hosted Krotri Drive with Heather and "Krotri is operated by busnes.app LLC. Built on Ky Technologies.". Saved Ocean and Ky theme choices move to Keystone and Damson; a theme of the other brand falls back to the build's default. Krotri web icons are not included yet.
- **A private hosted build (`-tags kyhosted`).** It opens multi-tenant startup, runs only
  `KYDRIVE_TENANCY=multi` and accepts only the Krotri identity provider, exactly
  `https://id.krotri.app` or the qualification cell `https://id.staging.krotri.app`. It refuses
  the single-tenant and local-account commands (`apply-setup`, `init-admin`,
  `rename-local-admin`, `set-directory-role`, `bulk-init`, `migrate-postgres`). Release images
  refuse a binary built with it. Release and end-to-end test builds are unchanged.
- **Every workspace can be a vault (server half).** With both vault keys and
  `KYDRIVE_VAULT_WITNESS_URL` (the witness's HTTPS origin), `GET /api/vault/config` turns the
  web vault on, the app's own origin links a `vault-browser` device and signs vault and
  recovery requests, and `/api/vault-witness/{log}` relays checkpoints to the witness.
  `PUT /api/vaults/{id}/workspace` binds a fresh vault to an empty workspace for good (drive
  schema 46); workspace JSON carries `"vault"`. In a bound vault, workspace roles cap vault
  roles, members who lose the workspace keep only the membership records, and the workspace
  refuses plaintext files and folder names with 409 "This workspace is end-to-end
  encrypted". Deleting a bound workspace is always recoverable; purging it removes its vault. `KYDRIVE_KEY_STEWARD` accepts
  only unset or `off`: any other value refuses startup, because the Enterprise Key Steward is
  not built. Without the new settings nothing changes. A member demoted below workspace editor
  loses editor room and checkpoint writes at once, even through an unexpired edit grant.
  `/api/vault-uploads/` joins the vault browser's CORS routes (`Content-Range` allowed,
  `Upload-Offset` exposed). A bound workspace's `used` (workspace JSON, deleted-workspace list)
  counts its vault ciphertext, as its quota does.
- **Hosted refuses KyPost save-to-drive.** A multi-tenant drive answers 403 `e2e_only` to
  KyPost's upload-ticket request and to uploads through a ticket, even one issued earlier, until
  KyPost encrypts attachments into a drop box. Single-tenant installs are unchanged.

- **Hosted refuses plaintext files.** A multi-tenant drive stores only end-to-end encrypted
  vault ciphertext (whole-drive E2E), so it answers 403
  `{"error":"This service stores only end-to-end encrypted files. Use the KyDrive app.","code":"e2e_only"}`
  to workspace uploads, every upload-session route, blank whiteboards, file downloads and guest
  links (listing, creating and the public view, download and upload routes), for every
  credential, before authentication, reading the body or touching storage. Vault routes are
  unchanged; the personal export is not refused yet.
  Single-tenant installs are unchanged.
- **Public links, server half (whole-drive E2E 6, guest links A).** A signed-in owner uploads
  ciphertext their browser encrypted to a key that stays in the `/s/#<id>.<key>` fragment;
  anyone with the link downloads it from `/api/public/{id}/content` without an account. The
  server stores no name, file ID or digest. Limits: 7 days by default and at most 30, at most
  100 downloads, 20 GB of anonymous downloads per account per UTC month, My files quota or the
  org pool, and on a hosted install nothing until 7 days after the org's first payment (none
  until KyIdentity publishes it). Staff routes take links down and record copyright strikes
  (three in twelve months closes the account) with counter-notice restore. Drive schema 47 on
  SQLite and PostgreSQL. Contract: `docs/PUBLIC-LINKS.md`. `POST /api/public-links` answers
  `path: "/s/#<id>"`.
- **Public links, browser half.** In an encrypted workspace, editors and managers get Public
  link on a file while the account may share: the browser decrypts the file, encrypts it to a
  fresh post-quantum hybrid link key, uploads it and shows `https://<drive>/s/#<id>.<key>` once.
  Settings → Files lists your links with Revoke, why sharing is off and copyright warnings to
  acknowledge. The `/s/` share page clears the fragment before any request, sends only the ID,
  decrypts the download in the browser and saves it only after the whole file verified; any
  unavailable link shows one message. All pages now carry `<meta name="robots"
  content="noindex,nofollow">`.
- **The web client on a hosted drive uses only the vault.** `GET /api/settings` carries
  `"e2e_only": true` on a multi-tenant drive (public tier, so before sign-in too). The web
  client then never requests a route that answers `e2e_only`: workspaces open only in the
  vault view (or say encrypted files are unavailable), Shared with me offers no download,
  editor, upload or new document, the share dialog has no guest links, Server settings hides
  the guest link policy, and the guest page and whiteboard editor say they are not available.
  Single-tenant installs are unchanged.

- Add bounded Go fuzz checks for cell names and trusted-proxy configuration, including canonical round-trips and retained failure inputs in CI. Runtime behavior is unchanged.

- **The web release can be rebuilt for KyVerify.** The drive and whiteboard now serve static
  HTML with integrity-checked scripts and block inline code and workers. The obsolete offline
  shell cache is retired; existing installs unregister it on an online visit. Whiteboard fonts
  are part of the build, including CJK; remove any `KY_EXCALIDRAW_FONTS_DIR` override. The release
  manifest is unsigned build output until the separate offline signing and logging step.

- **Hosted resumable uploads reserve quota before sending chunks.** Concurrent sessions can no
  longer both claim the same free grant bytes. The hosted file API adds a stable `reason` to
  HTTP 413 responses. The idle storage reporter selects changed or renewal-due orgs in one
  read, with the existing grant window and report cadence. For hosted fixtures, stop all
  replicas before the schema 45 upgrade; do not mix versions. Single-tenant uploads are unchanged.

- **Hosted downloads start one object-storage round trip sooner.** Opening a blob now GETs its
  first 4 MiB straight away and takes the size and ETag from that reply, instead of a HEAD
  first; later reads stay pinned to that ETag. A small file is one request (was two). A file
  over 4 MiB no longer fetches its start twice around the sealed reader's final-chunk check (a
  6 MiB file: three requests, was five). PUT bodies over 2 MB no longer wait for
  `100 Continue`. Multi-tenant publications in one org take turns per replica instead of
  aborting and retrying each other's serializable transactions; every check is unchanged. No
  configuration or upgrade step.

- **The image is distroless** (`gcr.io/distroless/static-debian12`, 122 MB, from 227 MB). It
  has no shell, `apk` or `wget`. Restic is the official static build, still 0.18.1.
  `/app/kydrive-server healthcheck` checks `/readyz` and is the image's `HEALTHCHECK`.
  **Upgrade:** a Compose file with the old `wget` health check marks the container unhealthy.
  Change it to `["CMD", "/app/kydrive-server", "healthcheck"]` as in `docker-compose.yml`.
  `docker exec … sh` no longer works. The uid (1000), paths, volumes, ports and environment
  are unchanged, and existing data and bulk repositories open as before.
  `KY_SESSION_SECRET_FILE` takes the session secret from a private file (a Docker secret), for
  deployments that read it with a shell entrypoint today.

- **The web app shows as Krotri Drive** (ky-ui 0.15.0). Titles, the install name,
  sign-in, About and web copy use Krotri Drive, Krotri Mail and Krotri Account; the
  install's short name stays Drive. The page titles and manifest name are now filled in at
  build time from ky-ui's `brand-build.json`. The Devices and link pages name the desktop
  and Android apps as Krotri Drive. `KY_APP_NAME`, headers, URLs and other IDs stay KyDrive.

- **The image is 73 MB smaller** (227 MB to 154 MB). Files are owned by uid 1000 when they
  are copied in, so a later `chown -R` no longer stores the binary and fonts twice. The uid,
  file modes, paths and volumes are unchanged; no upgrade step.

- **Hosted S3 blob uploads** can race one identical PUT after `800ms` to avoid a stalled
  request. Concurrent hedges are capped at one per replica. Set `KYDRIVE_S3_HEDGE_DELAY=0`
  to disable. Multipart, staging and single-tenant uploads are unchanged.

- **Hosted uploads wait for a pending storage grant** instead of reporting a quota error.
  They return a retryable 503 if the report still has not landed after 11 seconds. Writes
  over a confirmed storage ceiling still return 413.

- **Web sign-in starts with SSO on hosted installs.** Customers go straight to Krotri
  Account, with an explicit retry if sign-in fails. Only local staff administrators can
  use the hosted, rate-limited password API for recovery, and every use is audited.
  Self-hosted installs get the sign-in domains from KyIdentity's Suite settings, with
  `KYDRIVE_SSO_EMAIL_DOMAINS` as an optional override. With no readable domain list,
  the password form keeps its single sign-on button. Installs without SSO keep the password-only form.

- **Hosted upload conflicts** clean up the rejected blob only in its own organization, with a
  five-second cleanup budget. A disconnected upload client cancels the active object write.
  Slow uploads log separate timings for blob storage and metadata publication.

- **Multi-tenant suite groups** now use the elected worker's bulk revision feed instead of
  polling every org. Drive resumes across replica failover, stages changes until the org can
  serve them, and reconciles pending memberships after first sign-in (drive schema 44).
  Single-tenant group polling and the multi-tenant startup gate are unchanged.

- **Vault restore replay** can use retained witness and recovery evidence to restore
  verified membership history across multiple requests.

- **The web app shows as Zentri Drive** (ky-ui 0.13.0 brand config, branding spec batch 1).
  The page and whiteboard titles, the install name, sign-in, the sidebar, About and the web
  copy use the Zentri names (Zentri Drive, Zentri Mail, Zentri Account); references to the
  desktop and Android apps keep KyDrive until those apps are renamed. Sign-in ends with the
  brand line and About's "Developed by Busnes.app" becomes it: "Built on Ky Technologies.",
  or "Operated by busnes.app LLC and built on Ky Technologies." when the new
  `KY_OPERATED_BY_BUSNES` (default false) is set; public `/api/settings` reports it as
  `operated_by_busnes`. `KY_APP_NAME` (the KyRecovery capsule identity), the `app_name`
  setting, env vars, headers and the image stay Ky. CI runs ky-ui's `check-brand.mjs` on
  `web/`.
- **Vault metadata is metered** (Daybreak DB-H2). Membership records, editor bindings with
  their rooms and blob reservations, and tree statements (create, move, trash, restore, purge) with their nonces are charged to
  the org's lifetime vault metadata allowance (a million rows and 1 GiB, a tenth of that per
  member), and each vault may
  take 600 tree statements, 600 membership records and 240 editor bindings an hour. Past
  either the write answers 413 and stores nothing. A removal or demotion is charged but never
  refused; a key rotation or rekey draws on a separate allowance of the same size, so neither
  spends what other writes need. Drive schema 42 (`drive_vault_usage`,
  `drive_vault_rates`).
- **Fair vault limits and completion admission** (Daybreak DB-M1, DB-H3). Vault routes keep a
  per-address ceiling of 6000 requests a minute, then limit each signed device to 1200 and each
  org to 60000 a minute, so people behind one address no longer share one 240-request bucket.
  File and vault upload completions wait for a slot: at most 8 per cell and 2 per org run at
  once, and a free slot goes to the waiting org holding fewest. A completion that waits 20 s
  in vain answers 503 with `Retry-After` and keeps its session; a completion runs for at most
  2 minutes plus 1 second per 8 MiB, then can be retried. Drive schema 41
  (`drive_completions`).
- **Vault folders, sealed names and a signed change feed** (whole-drive E2E storage S2). A
  vault's files and folders form a tree: `POST /api/vaults/{id}/items/{item}` takes a
  member-signed `create`, `move`, `trash`, `restore` or `purge` statement, chained to the tree
  head, with client-sealed names and keyed name tags. A folder's trash and purge cover its
  subtree. `GET /api/vaults/{id}/feed` and `GET /api/vaults/{id}/tree` serve the feed and a
  snapshot, which `pkg/vaultclient` verifies. Trash, restore and purge now need a placed item
  and a chained statement; S1's unchained statements are refused. Drive schema 38.
- **Removed: Euro-Office and KyPost viewing copies** (whole-drive E2E decision 10, and 6 for
  viewing copies). `/editor.html`, `/editor-bootstrap.js`, `POST /api/drive/files/{id}/editor`,
  `/api/editor/download/{id}`, `/api/editor/callback`, `/view.html`, `/view-bootstrap.js`,
  `/api/drive/view-copies/{id}/editor` and `/close`, `/api/editor/view/{id}`,
  `POST /api/suite/kypost/view-tickets` and `PUT /api/suite/view/<ticket>` answer 404. The
  `KYDRIVE_EDITOR_*` settings, `docker-compose.office.yml`, the Euro-Office Kubernetes render
  profile (`deploy/render.py` now renders the drive only and drops `--editor-*` and
  `--kubernetes-drive`), `docs/EURO-DOCKER.md` and `docs/EURO-PROVENANCE.md` are gone. New file
  creates whiteboards only (the other `documents` kinds are 400); in the web app every file
  other than a whiteboard downloads. `GET /api/drive/status` drops `editor_configured` and
  `editor_revocations`, and KyPost status drops `viewer`. `drive_editor_sessions`,
  `drive_editor_documents`, `drive_editor_saves`, `drive_view_copies` and
  `drive_files.editor_epoch` stay, unused, until a later schema version drops them. The
  hourly retention pass removes viewing copies left in `<data>/view` once they are an hour old.
- **Multi mode keeps suspended orgs' data and founders' vaults (F9, F10, F12).** Retention,
  vault retention and the deleted-workspace purge pause for an org that is not active and
  enabled. Erasing a member keeps the vaults others are still in, charged to a remaining
  member's My files (hosted vaults are charged to the org pool), deletes the vaults no other
  member with an account is in, and their vault keys, recovery copies and uploads. Blob, checkpoint and staging
  removal happens in the owning org's namespace rather than across every org.
- **Multi-mode bootstrap (F2, L20).** An empty multi-tenant database gets its bootstrap
  administrator in the staff org; replicas starting together create exactly one, under a
  PostgreSQL advisory lock, and none fails. `init-admin` accounts land in the staff org too.
  Multi mode defaults `KY_SCIM_ENABLED` to false and needs no SCIM token. Multi-tenant startup
  stays refused in release builds.
- **Vault browser staging is test-build only (F13).** Release builds refuse
  `KYDRIVE_VAULT_BROWSER_ORIGIN` at startup; only the `-tags kye2e` test build accepts it.
- **Removed: organisation links, KyPost's links and fetch, and Email a link** (whole-drive
  E2E decision 6, owner's OQ4 answer (a)). `GET`/`POST /api/drive/{files|folders}/{id}/links`,
  `POST /api/drive/links/open`, the `/l/` page, `POST /api/suite/kypost/links` (both
  audiences) and `POST /api/suite/kypost/fetch` answer 404; a link made before grants nothing.
  The Share dialog has no organisation link section, the file menu no **Email a link**, and
  the picker (`/pick`, `GET`/`POST /api/drive/pick`) is gone: its link mode made organisation
  links and its copy mode fed fetch. KyPost's guest-link switch
  goes: `/api/drive/kypost` is `{paired,enabled}` and PUT takes only `enabled`, and KyPost
  status drops `guest_links` and `guest_max_days`. `DELETE /api/drive/links/{id}` still
  revokes guest links. `drive_link_users`, `drive_peer_guest` and `drive_peer_picks` stay, unused, until a later
  schema version drops them.
- **Vault recovery key (server).** Signed native devices register a recovery key and an
  encrypted copy of their vault key, fetch their own copy, rotate the recovery key, and replace
  their vault key with a recovery-signed request. Managers re-add a replaced member with a
  `rekey` record. Attempts are rate-limited and audited. Drive schema 36.
- **Removed: WebDAV, app passwords, MCP, agent tokens and folder zips** (whole-drive E2E
  decisions 3A, 5A, 14A). `/dav/`, `/mcp`, `/agent/skills/kydrive/SKILL.md`,
  `/api/auth/app-passwords` and `GET /api/drive/folders/{id}/zip` answer 404, and
  Settings → Phones & apps lists linked computers only. `KYDRIVE_MAX_ZIP_SIZE` is gone; the
  personal export keeps a fixed 10 GiB cap. The `drive_app_passwords` and `shared_dav_locks`
  tables stay, unused, until a later schema version drops them.
- **Removed: server search, thumbnails, previews and leaver handover** (whole-drive E2E
  decisions 1A, 2A, 14A). `GET /api/drive/search`, `/api/drive/files/{id}/preview`,
  `/api/drive/files/{id}/thumbnail`, `/api/drive/leavers` and its handover route answer 404;
  the `handover` CLI, the search box, quick look, image thumbnails and the Leavers page are gone,
  and a file without an editor downloads when clicked. `KYDRIVE_CONTENT_SEARCH` is gone, and the
  MCP `search_files` tool and its document text in `read_file` with it. The
  `drive_search_index` and `drive_search_queue` tables stay, unused, until a later schema
  version drops them; old `<data>/search`, `<data>/thumbs` and `<data>/text` directories can be
  deleted.
- **Large vault versions.** Signed devices upload ciphertext versions through resumable
  sessions up to `KYDRIVE_MAX_FILE_SIZE`. Each session is bound to its account, device and
  signed revision, and it commits only on a matching digest and size, a current editor and
  a fresh witnessed head. Vault ciphertext now counts against the founder's My files quota,
  or the org pool when hosted. The 1 GiB per-vault cap is gone. The single-request route
  keeps its 32 MiB limit.
- **Vault trash, purge and retention.** Editors trash, restore and purge vault files and older
  versions with member-signed deletion statements that every member can list and verify.
  Purges and the drive-wide trash age release the ciphertext and its quota; a purged file's CryptPad rooms are retired for good.

- **Native vault protocol.** A signed linked device can read its vault account and
  organization scope. The native client and browser staging fixture share the signed
  history, revision and editor binding implementation.

- **Vault Office co-editing.** Linked staging browsers can share live CryptPad edits
  in DOCX, XLSX and PPTX and save a signed encrypted revision through scoped rooms
  and quota-accounted checkpoints.
- **Vault browser staging.** An explicitly configured editor origin can link a vault-only
  browser, seal its keys locally, share an encrypted vault with a verified member, and
  rotate its key on removal. The proof exercises signed revisions and scoped room sessions.

- **Vault control-plane groundwork.** An opt-in signed-device API commits shared vault
  membership and key rotation. A separately operated HTTPS witness checkpoints the committed
  log without receiving member keys or file data. Signed devices stream ciphertext revisions
  and publish per-member room capabilities. Short-lived relay sessions check their binding
  and device at forwarding time. A standalone staging gateway protects WebSocket, history
  and signed encrypted-blob reads on a private relay network.

- **Hosted storage, cells and desktop identity (test builds).** Device linking and account
  lookup return exact KyIdentity issuer/subject and the registered org alongside legacy local
  IDs. Hosted startup wires `KYDRIVE_S3_*`, requires PostgreSQL and `KY_CELLS`, and stores
  sealed blobs, caches and upload segments under cell/org prefixes. Content search uses
  per-org sealed snapshots on S3, with shared generation-aware queues and CAS publication;
  erasure removes every nested org object and destroys its key. Single-tenant local blob and
  search formats stay unchanged. Release multi-tenant startup remains closed; this enables
  fixture qualification, not production hosted readiness.


- **Per-org data keys (multi-tenant, tenancy step K).** Each org has its own random data key,
  stored only wrapped under a key derived from the deployment key. Blobs, viewing copies,
  upload staging, thumbnails, text caches and file and folder names are sealed under it, so
  one org's bytes and names never open under another's key. The org purge destroys the key,
  so whatever the purge missed, such as a copy the object storage kept, can no longer be
  read. Single-tenant installs keep deployment-key sealing, unchanged byte for byte. Hosted content
  search uses the per-org sealed index described above. A multi-tenant test
  database or capsule made before this change is refused at startup; recreate it.

- **Org purge and Delete everything (multi-tenant, tenancy step 5).** An org KyIdentity
  reports deleted is purged after the next poll: every row and blob it held goes, one
  workspace at a time, and only its tombstone and a platform event with counts stay. A member's
  Delete everything hands each shared item in their My files, with its subtree and shares, to
  the active member with the strongest access to it (then the longest-standing), and deletes
  everything else of theirs, account included; it waits while the org is not active. A restore
  replays erasures, since the erased list is read again from the start.
- **The org storage pool (multi-tenant, tenancy D7).** In multi mode a write that adds bytes
  fits only within the org's unexpired grant from KyIdentity (`POST /api/suite/storage`),
  checked in the write's transaction; the per-workspace quota is not enforced there. Moves,
  handovers and anything that frees bytes always pass, so an org over its pool can still tidy
  up. The elected worker reports each org's drive bytes (versions plus viewing copies) and
  renews grants; a grant lasts at most 15 minutes from when its report was frozen. A stale
  answer (a restored database) stops that org's reports until `storage-seq` advances its
  sequence. Single-tenant quotas are unchanged; multi startup stays refused.
- **Multi-tenant PostgreSQL backups and restore (tenancy R3).** A multi-mode deposit
  snapshots PostgreSQL from one read-only transaction into the capsule's usual SQLite
  member, recording its tenancy; `restore-reset` and `migrate-postgres` keep that tenancy, so
  a capsule restores into an empty PostgreSQL database row for row. Single-tenant SQLite and
  PostgreSQL backups are unchanged; multi startup stays refused.

- **One replica runs the jobs and one backup runs at a time (tenancy R3).** In multi-mode
  PostgreSQL only the `scheduled-worker` lock holder runs background jobs, and a standby
  takes them over when it loses its session; scheduled, manual and CLI deposits take the
  `backup-run` lease, and a second is refused as in progress. The pool keeps at least three
  connections in multi mode. Single mode is unchanged; multi startup stays refused.

- **PostgreSQL session-lock primitive (tenancy R3 groundwork).** Internal replica jobs
  can reserve one session for exclusive named ownership; session loss cancels their
  context and every exit discards the connection. Single-mode calls are refused.
  Scheduled jobs and backup runs have not adopted it yet; multi startup stays disabled.

- **Shared configuration checks (tenancy R3 groundwork).** Multi-mode PostgreSQL replicas
  compare keyed fingerprints before bootstrap; explicit `accept-replica-config` records
  changed field names with its update atomically. Retained deployment/device keys and the
  tenancy/staff identity cannot be rotated this way. Single-mode startup is unchanged.
  Multi startup remains refused; shared-storage wiring and remaining R3/R4 gates are pending.

- **Org polls never rewind their shared cursor (tenancy R3).** A stale concurrent response
  can apply newer org rows but cannot lower `orgs_since`. Cursor reads/comparisons use
  64-bit integers on PostgreSQL as on SQLite. Page rows and cursor still commit together;
  single mode and the closed multi startup gate are unchanged.

- **Replica key loading (tenancy R3/D13).** Multi-mode configuration now requires retained
  external deployment/device keys and refuses local key copies before creating any files.
  Missing, corrupt or public identity seeds are never replaced. Multi startup remains
  disabled; single-tenant key creation and upgrades are unchanged.

- **Hosted members can export My files during scheduled deletion (tenancy groundwork).**
  A verified KyIdentity `export_only` claim opens a separate session of at most one hour,
  for existing members only. Its only product route, `GET /api/export`, downloads a zip of
  their own files, trash and retained versions with a hierarchy manifest. Ordinary access,
  shared-workspace access, editing and credential creation stay refused. Single-tenant
  sign-in and routes are unchanged; multi-tenant startup remains disabled until its other gates pass.

- **`/livez` and `/readyz` (tenancy R3).** `/livez` answers `{"status":"ok"}` without
  touching the database: use it for restarts. `/readyz` answers `{"status":"ready"}` while
  the server isn't stopping and the database answered a ping, and 503 `{"status":"unready"}`
  otherwise. The ping result is cached for one second. On SIGTERM, `/readyz` turns 503 and the
  server keeps serving for 5 more seconds, so a load balancer takes it out before requests
  fail; a stop therefore takes 5 seconds longer. The Compose healthcheck and the Kubernetes
  probes now use them. `/healthz` is unchanged.
- **Back-channel logout tokens act once.** A token must carry a `jti`; one already received
  answers 200 and changes nothing. On a multi-tenant install a logout by session ID ends only
  sessions in the token's org. KyIdentity's tokens already carry a `jti`.
- **PostgreSQL: a write outside a transaction reruns on a serialization failure.** Before, two
  requests updating one row at once, such as two completions of one upload, could fail one with
  a database error instead of its normal answer. SQLite is unchanged.
- **`migrate-postgres` moves a single-tenant SQLite install to PostgreSQL (tenancy R1b).** It
  copies every table into an empty database in one transaction and checks each table's rows
  and content before it commits; `-check` rolls the copy back. The target DSN comes only from
  `KY_MIGRATE_POSTGRES_DSN`. A SQLite server now holds a lock on its database
  (`ky_server.db.lock` beside it) for as long as it runs, so a second server or a migration
  on the same file is refused. Backups and content search still do not run on PostgreSQL
  (R3, R2). Steps: [Deployment](docs/DEPLOYMENT.md#moving-to-postgresql).
- **The drive store opens on PostgreSQL (tenancy R1a).** Before, a PostgreSQL install had no
  drive. Now it gets the full drive schema at first start, with the same triggers as SQLite.
  Every test runs on both backends in CI, apart from content search and backups, which stay
  SQLite only until steps R2 and R3. Single-tenant only: multi-tenant mode still cannot be
  enabled. A SQLite install is unchanged.

- **Suite groups and KyPost requests are bound to their org (tenancy groundwork).** On a
  multi-tenant install KyDrive reads suite groups once per active, enabled org, and each
  group's workspace, local group and members stay in that org: a member from another org is
  skipped and audited, and a workspace name is free per org. A signed KyPost request must name
  the account's `org_id` (else 400 `bad_body`), and an account in another org answers 404
  `no_user` and is audited. A single-tenant install reads suite groups as before and ignores
  `org_id` from KyPost. Multi-tenant mode still cannot be enabled.
- **Menus, dialogs, tabs and search run on Base UI (`@base-ui/react`, pinned, unstyled).**
  The ky-ui look is unchanged; keyboard and focus handling are no longer hand-rolled. Style CSP
  needs nothing new. The main bundle grows by about 57 KB gzipped.
  - Row and New menus flip or shift to stay inside the window. A mouse click opens a menu on
    the menu rather than its first item; Enter, Space and the arrows still start on an item.
  - Dialogs focus their `autoFocus` field (before, the close button took focus), return focus
    to whatever opened them on Escape, and lock the page behind them. A backdrop click still
    does not close one. Quick look and About remain native dialogs.
  - Server settings and workspace views are tabs: arrows move between them, Enter or Space
    opens one, and each panel is labelled by its tab.
  - The search box is a combobox: Down moves into the results, which are options, and Enter
    opens the highlighted one. The type chips are one tab stop that the arrows move along.

- **Sign-in, step-up, logout and the directory webhook bind accounts to their org (tenancy
  groundwork).** On a multi-tenant install, KyIdentity's `org_id` claim and webhook field are
  required. A sign-in for an unknown org polls KyIdentity's org list once, and an org that is
  not active and enabled signs nobody in or up. An account is created at first sign-in in the
  token's org, whatever `KY_SSO_AUTO_PROVISION` says, and a known account arriving with
  another org is refused and audited as `tenancy.org_mismatch`. KyDrive mirrors KyIdentity's
  orgs every 60 seconds, including each org's `storage_bytes` quota. A KyIdentity subject is
  one account there, the installer channel is refused, and suite groups are not read until
  they can be read per org. A single-tenant install ignores the claim, and nothing changes
  for it. Multi-tenant mode still cannot be enabled.
- **Fix: upgrading a database older than drive schema 20 that holds a file and a folder of
  the same name no longer fails at startup.** Since the org groundwork, schema 20's clash
  rename wrote `org_id`, which that schema does not have yet; it now writes the columns of its
  own schema, and the upgrade's later default places the rows in the default org.
- **Audit rows of guests and background workers name their workspace's org.** Guest-link
  downloads and uploads, trash and version retention, and workspace purges are recorded in
  the org of the workspace they touched. A single-tenant install, with one org, is unchanged.

- **Administration is bound to one org (tenancy groundwork).** Every administrator route now
  has a class: install-wide (`platform`), one org (`org`: the admin directory, audit, leavers,
  handover, deleted workspaces and restore), or single-tenant only (creating, renaming,
  deleting, re-quotaing and per-workspace retention of shared workspaces). Drive schema 28
  refuses the administrator role outside the staff org of a multi-tenant database. On a
  multi-tenant install, staff select the org with `X-Ky-Org`, see only that org, and every
  read is audited there; single-tenant ignores the header. The main store's audit rows now
  carry the account's org. Single-tenant behaviour is unchanged.

- **Access is scoped by org (tenancy groundwork).** Every grant now requires the account and
  the workspace to be in the same org, and an account acts only while its org is active and
  enabled. That covers browser sessions, password and KyIdentity sign-in, WebDAV passwords,
  agent, device and service tokens, guest and organisation links, and KyPost viewing copies.
  The people picker, share recipients, group grants, handover targets and organisation links
  stay inside the caller's org, and shared workspace names need only be unique within one
  org. A cross-org ID is refused exactly like one that never existed. A single-tenant install
  has one org that is always active, so its behaviour is unchanged; granting a group ID that
  does not exist is now a 400 instead of a database error.

- **Every row now belongs to an org (tenancy groundwork).** Drive schema 27 adds the org
  registry `drive_orgs` and an `org_id` column on every org-owned table. Upgraded rows go to
  the one default org (`00000000-0000-0000-0000-000000000001`), and SQLite triggers refuse a
  row in an unknown or deleted org, a changed `org_id`, and a row joining two orgs. The first
  start records `tenancy_mode=single` in `server_settings`. `KYDRIVE_TENANCY` accepts only
  `single` (the default); `multi` fails startup until multi-tenant mode ships. Single-tenant
  behaviour is unchanged, and no operator action is needed.

- **A KyIdentity MFA reset signs the account out.** The directory webhook's `user.mfa_reset`
  now ends the account's sessions, open editors and every credential it issued (WebDAV
  passwords, agent and service tokens, linked computers, guest links), audited as
  `sso.mfa_reset`. A login still finishing with a pre-reset ID token is refused too, a first login
  included. The
  account stays active, and the person signs in again. Before, the event was ignored.

- **Directory webhook speaks KyIdentity's suite webhook.** `/api/sso/kysignon/sync` now
  verifies `syncauth` headers (`X-KySignOn-Signature: v1=…` over timestamp, event type, event
  ID and body hash, plus `X-KySignOn-Timestamp`, `-Event-Type` and `-Event-ID`) and reads a
  SCIM user resource. A bare body HMAC in `X-KySignOn-Signature` or `X-Signature-SHA256`, and
  the old `{event, id, username, …, timestamp}` body, now get 401. Pair KyDrive in KyIdentity
  as a `suite_webhook` system with `KY_KYSIGNON_HMAC_SECRET` as its signing secret before
  upgrading if you use this route. Events apply in `meta.version` revision order; migration 11
  renames `users.directory_ts` to `directory_rev` and zeroes it, with no operator action.

- Keep SQLite `v1.62.0` with its upstream-required libc `v1.80.1` and memory `v1.12.1`; defer independent updates of those runtime dependencies.

- Full Go checks use a fresh run and a 20-minute per-package timeout in CI and local Makefile targets. The real-password API suite can exceed Go's ten-minute default under race/FIPS instrumentation. Test assertions and cryptographic settings are unchanged; no production behavior or data migration changes.

- Prepare application version `0.6.1` (from `0.6.0`) for the compatible dependency refresh. Rebuild or install the updated application; this version bump requires no additional data, account, key or configuration migration.

- Refresh compatible dependency versions and lockfiles. Rebuild or install the updated application; no database, configuration, account or key migration is required.

- **Devices must sign.** `POST /api/devices/token` refuses a link without `publicKey` (400,
  the code is not spent). A device linked before signing gets 401
  `{"error":"device_key_required"}` and must be linked again; a revoked one is still told
  `device_revoked`, so it wipes. Upgrade the desktop and Android apps first.
- **Signed TLS pin rollover.** KyDrive keeps a never-rotated Ed25519 identity key
  (`<data dir>/identity.key`, or `KYDRIVE_IDENTITY_KEY_FILE`), sealed in every backup capsule.
  `POST /api/devices/token` and `GET /api/drive/device` add `identity_key` (std base64, 32
  bytes). Public `GET /api/devices/tls-pin` (10 a minute per client, `no-store`) answers
  `{host, pin, issued_at, signature}`: `pin` is `sha256/<base64 SHA-256 of the SPKI>` of the
  leaf `KY_APP_URL` serves, and `signature` is Ed25519 over
  `kydrive-tls-pin/1\n<host>\n<pin>\n<issued_at>` (golden vector
  `internal/api/testdata/tls-pin-v1.json`). 503 without an `https` `KY_APP_URL` or when the
  server cannot read its own certificate through system trust. A pinning client survives a
  certificate renewal without re-linking. Set `KYDRIVE_TLS_CERT_FILE` to the reverse proxy's
  certificate (PEM) so only that key is signed. Behind Cloudflare Tunnel, where there is no
  certificate to mount, `KYDRIVE_TLS_PIN_PROBE=true` signs what a probe of `KY_APP_URL` reaches
  instead (warned at startup). With neither, the route answers 503.
- **Signed device requests.** `POST /api/devices/token` takes an optional `publicKey` (P-256
  SPKI DER, std base64). A device that enrolled one must sign every request with
  `KyDrive-Date`, `KyDrive-Nonce`, `KyDrive-Content-SHA256` and `KyDrive-Signature`
  (`kydrive-request-v1`, `internal/api/devicesig.go`, golden vector
  `internal/api/testdata/device-signing-v1.json`); its `kyd_` token alone then gets 401, and a
  replayed or altered request is refused. Devices linked without a key keep working until the
  clients sign. Schema 26 adds `drive_devices.pubkey`.
- **Open mail attachments read-only (KyPost).** KyPost can send one received Office or PDF
  attachment as a viewing copy: `kypost.drive.view` (`POST /api/suite/kypost/view-tickets`)
  reserves it and a one-time `PUT /api/suite/view/<ticket>` stores it; the person opens it at
  `/view.html` in Euro-Office's view mode (no edit, download or print). It is visible to its
  owner only, never shared, listed, searched or backed up, counts against My files' quota and
  is deleted when the viewer closes or after 24 hours. Status adds `viewer`. Schema 24.
- **Suite groups.** When KySignOn is configured, KyDrive reads KyIdentity's suite groups
  (`GET /api/suite/groups`) every 60 seconds and gives each one a shared workspace, keyed on
  the group's ID: its name follows the group (numbered `Sales (2)` on a clash), and its members
  are exactly the group's listed members with a KyDrive account, as editors; KyDrive
  administrators are never added. A group KyIdentity lists as archived has its workspace
  archived in Deleted workspaces with its files kept; turning it on again restores the same
  workspace. Suite group workspaces are never purged or removed. A failed or refused call
  changes nothing. Schema 25 adds `drive_suite_groups`. See `docs/SUITE.md#suite-groups`.

- **Content searches are rate-limited.** Searches that look inside files are limited to 60 a minute
  and 600 an hour per user, web and MCP together. Over the limit `GET /api/drive/search` answers
  429 `{"code":"rate_limited"}` with `Retry-After`, and MCP `search_files` returns an error.
  Name-only searches are not limited.
- **Prefix and phrase search.** In the search box, `GET /api/drive/search` and MCP
  `search_files`, `conf*` (3 or more letters) matches words starting with them, up to the 100
  found in most of the files the user can read, and `"site report"` matches the words together in that order, across
  line and page breaks, checked in the best 200 matches within half a second. Responses add
  `contents.unverified` (files not checked for the phrase, left out) and
  `contents.expanded_truncated` (MCP: `unverified`, `prefix_capped`); snippets highlight the
  phrase. Names match without the quotes and the `*`. A sealed vocabulary
  (`<KY_DATA_DIR>/search/vocab`) serves the prefixes; after the upgrade it is built in the
  background from the sealed text cache, with no reindex, and whole words work meanwhile. See
  `docs/CLIENTS-AND-EDITOR.md#search`.
- **Search finds what is shared with you.** The search box and `GET /api/drive/search` also
  search the live items in Shared with me, by name and by content: a shared file, or a shared
  folder and everything live inside it. Such a result carries
  `"shared":{"from":"<name>","role":"<role>"}`, its `path` starts at the shared item, and in the
  web app a shared file opens its preview and a shared folder opens in Shared with me. Access is
  checked on every search and again for each shared result before it is returned, so a revoked
  share drops out at once. MCP `search_files` and service tokens are unchanged: own workspaces
  only. No index change. See `docs/CLIENTS-AND-EDITOR.md#search`.
- **Link a phone by QR code.** Settings → Phones & apps → Devices has **Link a phone**: after
  step-up, `POST /api/devices/phone-code` returns `{link, expires_in}`, where `link` is
  `kydrive://link?srv=<KY_APP_URL>&code=<code>`, a code that works once for 120 seconds. KyDrive
  for Android scans it and redeems it with `POST /api/devices/token`
  `grant=qr&code=&name=&platform=android|ios`, getting the same `kyd_` device credential as a
  computer. The dialog names the phone that used the code, with Revoke. A computer's code and a
  phone's code never redeem as each other. The list is now **Devices** and shows phones too; the
  20-device limit counts both.

- **Search by file type.** The search box shows a row of type chips (Folders, Documents,
  Spreadsheets, Presentations, PDFs, Images, Videos, Audio, Archives); the choice is kept in the
  address as `?type=`, so Back works, and a type alone lists everything of that type.
  `GET /api/drive/search` and MCP `search_files` take an optional `type` (unknown: 400
  `bad_type` / a tool error) and accept an empty query with a type. Types come from the name's
  last extension; nothing new is stored. See `docs/CLIENTS-AND-EDITOR.md#search`.
- **Guest links from KyPost (suite contract K).** `kypost.drive.link` takes
  `"audience":"guest"`: a view-and-download guest link on a `Mail attachments` file, only while
  the administrator's guest-link policy is on and the person turned on **Settings → Files →
  Let KyPost create guest links for people outside the organisation** (off by default, shown
  only while the policy is on), for 1 to the policy's `max_days` days; otherwise 409
  `guest_links_off` or 400 `bad_body`. Listed with the file's guest links and audited as made
  through KyPost. `kypost.drive.status` adds `guest_links` and `guest_max_days`. Schema 23 adds
  `drive_peer_guest`. See `docs/KYPOST.md`.
- **Email a link (suite contract J).** A file's menu offers **Email a link** when the person
  may share it and KyPost is in their KyIdentity suite list. It makes an ordinary organisation
  reader link (1, 7, 30 days or never) and opens KyPost's `/compose` deep link in a new tab with
  the file name as subject and the link in the body; nothing is sent until the person sends it.
- **KyPost can fetch a file picked for it (suite contract I2).** New signed route `POST
  /api/suite/kypost/fetch` (`kypost.drive.fetch`, `{sub,issuer,file_id,max_bytes}`) answers
  the raw bytes of a file the person chose in the picker's copy mode within the last 24 hours
  and may still read; anything else is 404 `not_found`, larger than `max_bytes` 413
  `too_large`. This is narrower than the contract's "any file the user may read" so the pair
  secret alone never reads a person's drive. See `docs/KYPOST.md`.
- **KyDrive picker for other suite apps (suite contract I).** `/pick?origin=&mode=link|copy`,
  opened as a popup by a suite app, lets a signed-in everyday person choose up to 20 files they
  may share and, only on the confirming click, sends them to the opener with
  `postMessage` at exactly that origin. The origin must be the `https` origin of an app in the
  person's KyIdentity suite list. Link mode makes reader organisation links (1, 7, 30 days or
  never); copy mode, for the paired KyPost only and with the person's KyPost switch on,
  records the files as picked for 24 hours. New session routes `GET`/`POST /api/drive/pick`;
  schema 22 adds `drive_peer_picks`. See `docs/SUITE.md`.
- **KyPost can save and share files (suite contract C).** When KyPost is paired (by
  KyIdentity, or `KYDRIVE_KYPOST_URL` and `KYDRIVE_KYPOST_SECRET_FILE`), KyPost uploads mail
  attachments into the person's own My files, folder `Mail attachments`, and shares them by
  reader organisation link. New signed routes `POST /api/suite/kypost/upload-tickets`,
  `/links` and `/status` (syncauth v1 under the pair secret) and the ticket upload `PUT
  /api/suite/upload/<ticket>`, the only route that answers CORS for another origin (the paired
  KyPost's, without credentials). Each person chooses under **Settings → Files → Let KyPost
  save and share my files** (default on when KyIdentity paired the apps, off when the
  environment did); **Server settings → System** shows the pairing. KyPost's access is a new
  peer context in `access.go` that can add files to that folder and link them, nothing else.
  Schema 21 adds `drive_peer_settings`, `drive_peer_folders` and `drive_peer_tickets`. See
  `docs/KYPOST.md`.
- **Office networks skip the per-address sign-in limit.** Staff behind one NAT address share
  the per-address windows (20 sign-ins a minute, 10 password changes a minute, 20 failed WebDAV
  app-password sign-ins a minute) and can trip them together. An administrator lists the
  office's networks under **Server settings → Office networks**, or the operator sets
  `KY_RATE_LIMIT_EXEMPT_NETWORKS`; the two lists are combined. Requests from a listed network
  skip those windows (and the step-up's share of the sign-in window) only; per-account windows,
  the CAPTCHA and the limits on agent tokens, device tokens, linking, organisation and guest
  links still apply. Empty by default. Ranges broader than /16 (IPv4) or /48 (IPv6), loopback
  and invalid entries are refused, at startup for the variable and with 400 for the setting.
  The match uses the address resolved through `KY_TRUSTED_PROXIES`. New admin routes GET and
  PUT `/api/settings/rate-limit-networks` (`{networks}`; reply `{networks, environment,
  exempted}`), audited as `admin.rate_limit_networks`. List only networks you control: never
  guest Wi-Fi, a VPN exit or the reverse proxy's address.
- **One shared office budget per limit.** All listed networks together get 200 sign-ins,
  200 password changes and 200 failed WebDAV app-password sign-ins a minute past the
  per-address windows; beyond that their requests meet the ordinary per-address window
  again. One host inside an office therefore cannot make unbounded attempts, nor create
  enough per-account counters to push live ones (and their lockouts) out of the limiter.
  The screen's count includes only requests that actually skipped a per-address window.
- **WebDAV reserves its per-account window before checking an app password.** Concurrent
  wrong guesses at one account could all pass the 10-per-15-minutes check before any was
  counted; now each takes its place first and hands it back on success. Sign-in also hands
  its reservation back when the account lookup fails with a server error.
- **ky-primitives moves to the revision with `netallow`.** It also brings the library's own
  split-file join: capsule `restore` of a database with missing or renumbered parts is still
  refused and writes no database, but the error is now `recoveryclient.ErrSplitParts`
  ("split file parts do not add up") instead of `backup.ErrDatabaseParts`.
- **Guest links are credentials.** `POST /api/drive/{files|folders}/{id}/guest-links` answers
  403 `{"code":"step_up_required"}` without a step-up in the last five minutes (Bearer callers
  included); the Share dialog asks "Confirm it's you" and retries. A password change, reset or
  replacement, and a directory deactivation, revoke the account's guest links; reactivation does
  not bring them back. Creation rechecks the browser session in its transaction, so an in-flight
  request cannot mint a new link after its login was revoked. Organisation links are unchanged.
- **Purges go through the parent.** `DELETE /api/drive/files/{id}`, `DELETE
  /api/drive/folders/{id}` and `DELETE /api/drive/files/{id}/versions/{revision}` need manager
  rank on the item's parent (a file's own share does not count). A share holder purging the
  shared item itself, or its versions, now gets 403 instead of 204; inside a folder shared as
  manager nothing changes.
- **Desktop account ID.** `POST /api/devices/token` also returns `user_id`, the account's
  immutable ID. New `GET /api/drive/device` (device token only) answers `{user_id, user}`.
- **Folder trash precondition.** `PUT /api/drive/folders/{id}/trash` takes an optional `head`, a
  change-feed position: 409 when a change after it names the folder or a live item beneath it
  (or it is below the pruned history). Without `head` the route behaves as before.
