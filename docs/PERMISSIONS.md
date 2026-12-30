# Permissions

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

## Identity and permissions

Register an OIDC application in KyIdentity using callback `<drive origin>/api/sso/kysignon/callback` and back-channel logout URI `<drive origin>/api/sso/kysignon/backchannel-logout`. The routes retain the base's name; set `KY_KYSIGNON_ISSUER` to the actual KyIdentity issuer, with its client ID/secret. Keep `KY_SSO_AUTO_PROVISION=false`. A verified OIDC `sub` must equal the user's SCIM `externalId`; username and email do not link accounts.

Self-hosted installs with SSO read the email domains set in KyIdentity under **Administration › Suite settings** using the existing OIDC app credentials. No new configuration is needed on upgrade. A nonempty `KYDRIVE_SSO_EMAIL_DOMAINS` still overrides KyIdentity; remove it to follow the central list. Overrides take comma-separated ASCII DNS names (use Punycode A-labels for internationalized domains), for example `example.test,subsidiary.test`.

With a usable list, users enter an email first. Matching ignores case, recognizes equivalent Unicode and Punycode domains, and does not match subdomains automatically. A match can continue to KyIdentity with the address as a sign-in hint or choose **Use a password instead**. A nonmatch opens the password form. When the list is empty or unavailable, the password form opens directly with **Continue with single sign-on** still available. The domain is only a routing hint: it neither looks up an account nor changes the OIDC subject binding. Installs without SSO keep their password-only form.

The hosted web flow sends signed-out visitors straight to Krotri Account. A cancelled or failed sign-in, or a second automatic attempt within one minute, needs an explicit **Try again**. A multi-tenant server has no passwords and no local accounts: the password routes answer `404`, and a start disables local accounts that an older release or a restored database left (they aren't deleted). **If KyIdentity is down, there are no administrator pages; work on the server directly.** Someone who is signed in already stays signed in, but can't confirm anything afresh.

Signing out in KyIdentity ends the KyDrive sessions of that sign-in and leaves linked computers and phones connected. "Sign out other sessions", an administrator's Revoke sessions and a password change or reset in KyIdentity also disconnect every computer and phone the account linked up to that second (a link counts from the sign-in or confirmation its approval rested on); the user links each again. A password change removes no files. When the person or an administrator revokes the account's access on purpose and KyIdentity says so (`ky_reason: "access_revoked"`), its computers and phones remove their KyDrive files, as after the account is disabled, also one whose link had expired within the last year. Edits that were never uploaded stay on the computer, in `Unsynced`. A server whose policy is locked to keep files on devices only unlinks them. All of these also end the service tokens the account made or renewed up to that second, and every one it made on a KyDrive release from before this rule, whenever that was. This needs KyIdentity to hold KyDrive as client `kydrive` with the back-channel logout URI above, and a KyIdentity release that sends it. See [Linked computers](CLIENTS-AND-EDITOR.md#linked-computers).

A service token gives a script access to one shared workspace. It belongs to the person who made it or last renewed it, and ends when:

- a workspace manager revokes or renews it (renewing gives a new token);
- 90 days have passed since its maker last signed in or confirmed it was them before making it;
- its owner signs out everywhere, or their password is changed or reset, in KyIdentity or for an account with a local KyDrive password;
- their second factor is reset in KyIdentity;
- its owner's account is deactivated, or the workspace is deleted.

It also stops working while its owner lacks the access it carries. An ordinary sign-out does not end it. After signing out everywhere, create a new token for each script; the old one cannot be renewed.

When KyIdentity suspends an organization, schedules its deletion or turns KyDrive off for it, KyDrive pauses its people instead of signing them out: every request is refused with `403` and the code `org_not_active` (a linked computer asking for a workspace's changes gets `503`, so it waits and keeps its files), and sessions, linked computers and phones, service tokens and files stay and work again when the organization does. A sign-in that was only for downloading one's files ends with such a notice; whoever may still download signs in again. A person whose own account is disabled, or who loses the app, is signed out of everything as before, also during a pause, and their linked computers and phones remove their synced files (edits that were never uploaded stay). **Let people update their desktop and phone apps before you install this release:** a desktop app before the one that asks the server twice removes the files after a single answer, and an older phone app removes them for any revoked link. After KyIdentity is restored from a backup, sessions and linked devices end as expired: each asks for a new sign-in and removes no files. **Update every KyDrive replica before a KyIdentity release that sends these reasons, and don't turn the app off for anyone before both are updated.** The same order holds for a KyIdentity release that sends the sign-outs described above: an older KyDrive replica can still make a service token or a device link that such a sign-out misses. Wait ten minutes after the last old replica has stopped. If the notice that KyDrive was turned off comes before the account's own update, KyDrive asks KyIdentity whether the person may open it and pauses the account at once if not. The next update from KyIdentity lifts that, but not within the first minute: such an update may have been sent before KyDrive was turned off, so it is answered `503` and KyIdentity sends it again. If one is ever missing, resync KyDrive's connector in KyIdentity. If KyIdentity doesn't answer, or KyDrive gets no account updates from it, the sign-in, the linked computers and phones and the service tokens end as expired: the person signs in and links them again, makes new tokens, and no files are removed. While KyIdentity's list of organizations can't be read after such a notice, every request of that organization's people is answered `503`, and nothing ends. An edit over SCIM that doesn't mention `active` changes nobody's access.

**Stop every older KyDrive server before you start the first one of a release that keeps expired links** (the changelog says so), **and don't go back to an older release afterwards if you can avoid it.** An older server costs the same beside the new one as in its place, on a self-hosted installation as on a hosted one, and for computers as for phones:

- It tells a device whose link expired that it was unlinked, however the link expired: unused for too long, at its end, or by a password change. The device keeps its files and forgets its link, so nothing said later reaches it.
- It deletes the links that ran out, and after 30 days those that a restore ended. If such an account is disabled or deleted, or its access is revoked, more than 30 days later, its devices don't hear of it and keep their files.
- After a restore of a hosted database it says "unlinked" to a device whose link had expired, where this release has it try again until KyIdentity has sent the account.
- It takes a revocation on purpose (`access_revoked`) for an ordinary sign-out: devices are unlinked and keep their files. KyIdentity's notice counts as delivered then and doesn't come again; revoke the access once more after the update.

**Before going back to an older KyDrive release,** make sure that no organization is suspended or scheduled for deletion, that KyDrive is on for everyone who should have it, and that `SELECT COUNT(*) FROM users WHERE status='paused'` gives 0. The older release doesn't know a pause: it deletes a paused person's session at their next request and turns their linked devices away as signed out. Until you are back on the newer release, suspend no organization and don't turn the app off: that signs everyone concerned out, and turning the app off also disconnects their computers and phones for good.

The upgrade that adds back-channel logout signs KyIdentity users out once: sessions from before it carry no KyIdentity login ID, so no logout could reach them. Local accounts stay signed in.

Configure a KyIdentity outbound SCIM system at `<drive origin>/scim/v2` with `KY_SCIM_TOKEN`. Enable group delivery and assign the required users/groups. KyDrive supports exact `externalId` reconciliation, user PUT/deactivation, groups PUT/delete and atomic membership replacement. An `externalId` is immutable. Application administrator privilege is separate from directory roles; incoming `roles=admin` cannot elevate it. The break-glass local administrator cannot be modified through SCIM.

The directory webhook at `<drive origin>/api/sso/kysignon/sync` takes KyIdentity's signed suite webhook (a `suite_webhook` system whose signing secret is `KY_KYSIGNON_HMAC_SECRET`, 16 bytes or more). It creates, updates, pauses, deactivates and deletes accounts by subject, ends an account's sessions, service tokens and linked computers and phones when KyIdentity resets its second factor (no files are removed, and its guest and public links stay), and updates a SCIM-provisioned account rather than duplicating it. It never sets the administrator role. When KyDrive can't apply an update now, because its database is away or it doesn't know the organization yet, it answers `503` and KyIdentity sends the update again. The same goes for a new person whose username still belongs to somebody whose deletion hasn't arrived. The new account has nothing of the deleted one. An update that comes after a newer one is acknowledged without effect; if its revision is lower, the server logs `ignored revision`. A single line is an update that came late. If they go on, KyIdentity's clock was set back or its release is too old: nothing it sends has an effect then, a disabling included, until its numbers pass the old ones. Senders that sign the body alone, the format before KyIdentity's `syncauth`, are refused.

Create a workspace in KyDrive and grant a KyIdentity group reader, editor or manager access. Grants inherit throughout the workspace. An administrator can configure quotas/grants and view audits, but needs a group grant to read document content. An administrator can rename a shared workspace (Workspace settings > Workspace; names stay unique ignoring case, deleted workspaces included until they are purged) and delete it. Workspace managers cannot; shared workspaces have no single owner. Deleting stops all access at once: members, people it is shared with and linked computers (which drop their copy) no longer see it, and its organisation and guest links, service tokens and open editor sessions are revoked for good.

- An empty workspace (no files or folders, nothing in its trash, no upload in progress) is removed at once, after a confirmation.
- A workspace with files or folders asks the administrator to type its name. Its files, folders, versions and trash are kept, unreadable by anyone, under Workspaces > Deleted workspaces for the drive-wide trash age (Settings > Trash, default 90 days). Until then an administrator can restore it: its group permissions and shares apply again, revoked links and tokens stay revoked. After that the hourly retention worker purges it as actor `system`; blobs still used by a copy elsewhere stay. With the trash age 0, deleted workspaces are kept until restored.

On a self-hosted KyDrive, KyIdentity suite groups get one shared workspace each, with the group's members as editors and never KyDrive administrators; archived ones are deleted recoverably and never purged ([Suite groups](SUITE.md#suite-groups)).

Each step is audited (`workspace.deleted` with the name, item counts and what was revoked; `workspace.restored`; `workspace.purged`). Backups taken before the purge still hold the workspace until their own retention ends; there is no per-workspace restore, so only a full restore brings back a purged workspace. My files cannot be renamed or deleted. Workspace files survive deletion of any employee or group. A manager can issue reader/editor service credentials scoped to their workspace, expiring after 90 days and invalidated when that user's membership or account ceases to authorize them.

The main sidebar lists My files and shared workspaces. Each active account gets one private workspace, initially 10GiB; its owner can edit files, and group grants cannot expose it to others. Shared workspaces use group grants. New file creates a blank whiteboard in the selected workspace and opens it; there is no blank Office file (Euro-Office is removed, whole-drive E2E decision 10). The UI also provides folders, upload/download, versions, trash restore, quotas, operational status and audit. The people/group action links to KyIdentity; it does not duplicate the directory or embed another administration application.

To make an installation owner an application administrator, run the audited operator command inside the drive container:

```sh
/app/kydrive-server set-directory-role -subject <exact-KyIdentity-subject> -role admin
```

This preserves the directory account and revokes its existing sessions; sign in with KyIdentity again. Use `-role user` to remove the grant. SCIM roles do not assign application administration, and offboarding still disables administrators. The distinct local `recovery-admin` account is for recovery; deployment credentials belong in an operator-controlled secret location.

### Administrators of a multi-tenant server

KyIdentity decides. A person of the staff organization (`KYDRIVE_STAFF_ORG`) with the role `kydrive.admin` on the KyDrive application becomes a platform administrator when they sign in, and an ordinary user again when they sign in without it. Nobody from another organization can become one, whatever their roles say. `set-directory-role`, `init-admin` and `rename-local-admin` don't apply there.

Every change an administrator makes there, such as a server setting or restoring a deleted workspace, asks them to confirm it's them with KyIdentity, unless they did in the last five minutes. That includes a workspace's group permissions, unless they manage that workspace through a group of their own: a manager isn't asked.

**When the role is taken away**, an open session can still read the administrator pages until the person signs in again anywhere or confirms something with KyIdentity, whichever is first, and at the longest until the session ends: 8 hours without use, 24 hours in any case. A change is refused, because the confirmation it needs reads the role again.

**Known limit:** a confirmation made while the person still had the role counts for five minutes, so for that long they can still change something; to end it at once, end the person's sessions in KyIdentity or disable their account.

**Before you install the release that brings this**, create the role in KyIdentity and give it to the staff who need it. Until one of them has it, nobody can open the administrator pages. After going back to an older release the local administrator stays disabled; `init-admin` on that release enables it again.

A multi-tenant server makes no sealed backups either: a capsule would hold the data of every organization. Back up its database and object storage instead. The Recovery page says so, and a stored pairing, key pin or schedule is ignored and named in the log at the start.

## Sharing

On a multi-tenant server with people folders on, people share encrypted folders with each other under **Shared folders** ([People folders](VAULT-INTEGRATION.md#people-folders)). Only there does nobody get in without a manager's click. To choose the right person, everybody active in the organization can see their colleagues' names and mail addresses there, as in KyPost's address book. In an encrypted group workspace, a manager's browser goes on adding everybody the group's grant lets in, by itself.

Beyond workspace group grants, any folder or file can be shared with a person or a group as reader, editor or manager from its Actions menu. A folder share covers everything inside it. Shares only add access; they never take away what a workspace grant gives. Workspace managers share; editors can share up to editor access when a manager turns on "Editors may share" in Workspace settings. People who received a share, even as manager, cannot pass it on. The owner of My files can share from it too; those shares stop while the owner's account is deactivated and are dropped when an administrator hands the files over. Moving a file to another workspace drops its shares.

Organisation links are removed (whole-drive E2E decision 6): the Share dialog no longer makes them, their routes and the `/l/` page answer 404, and a link made before grants nothing.

A **guest link** shares one file or folder with people who have no account. It is off until an administrator turns it on under Settings > Guest links, which also sets the longest a link may last (default 30 days). A guest link is view and download only, or upload-only into a folder, where guests send files without seeing what is there. It always expires, can need a password (send it separately), and stops working if its creator loses the right to share the item. Because it outlives your sign-in, creating one asks you to confirm it's you (your password, or a fresh KyIdentity sign-in) unless you did so in the last five minutes. Deactivation of the creator's account ends their guest links for good: reactivation does not bring them back. A changed or reset password, in KyIdentity or a local KyDrive one, and a two-step reset end none: if somebody else may have used the account, look through its links and revoke what it didn't make. Guest pages send no referrer, ask search engines not to index them and set no cookies; turning guest links off stops all of them at once.

Items shared with you outside your own workspaces, or at a higher role than your workspace access gives you, appear under **Shared with me**, where you can browse shared folders and open or download files. Inside a folder shared with you as editor or manager you can also upload files, create folders and documents, and rename or move to trash what is in it (Move to trash asks first: the item goes to the trash of the drive it was shared from, which you cannot open, so ask whoever shared it to restore it); the shared folder itself, and a file shared on its own, stay where and as the owner put them (you cannot rename, move, trash or permanently delete them, or delete their old versions), and you cannot share them further.

## KyPost

When KyPost is paired, each person decides under **Settings → Files** whether KyPost may save
their mail attachments (on by default when KyIdentity paired the apps, off when the operator
did). KyPost then saves mail attachments into a `Mail attachments` folder in that person's My
files, as their own ordinary files. It cannot open, list, download, move, delete or share
anything and never reaches shared workspaces; dedicated installer administrators and local
accounts cannot be named by it. Its links, guest links and file fetch, and KyDrive's **Email
a link**, are removed (whole-drive E2E decision 6, OQ4 (a)). Details and the wire contract: [KYPOST.md](KYPOST.md).

## Picker

The picker that let another suite app ask a person to choose files in KyDrive (`/pick`) is removed (whole-drive E2E decision 6, OQ4 (a)): its links and file copies needed the server to read files. Details: [SUITE.md](SUITE.md).

## Leavers

A deactivated or deleted account's My files stay until the account is erased. Server handover is removed (whole-drive E2E 14A): under end-to-end encryption a member re-wrapping keys, or the Enterprise Key Steward, hands files over.

## Retention and permanent delete

Trashed items are permanently deleted after 90 days by default, in every workspace including My files. An administrator changes that age, or turns it off with 0, under Settings > Trash. A manager of a workspace (or the owner of a personal one) can permanently delete trashed files and folders, delete a non-current version, or empty the trash; each action is audited and confirmed in the UI. An administrator can set per-workspace retention on shared workspaces: `trash_days` (purge items trashed longer than N days, overriding the drive-wide age; 0 follows it) and `keep_versions` (keep only the newest N versions; 0 is off). An hourly worker applies the policies as actor `system` and logs how many items it skipped. Files trashed before trash timestamps existed count from that upgrade; anything trashed longer ago than the drive-wide age is purged on the first run after upgrading to it. The same worker removes upload staging files and blobs no version names once they are an hour old. Backups still hold purged bytes until their own snapshots are retired. Known limitation: if a purge removes a blob during the hard-link pass that follows a bulk backup's database snapshot, that run fails loudly and is retried at the next interval.
