# Everyday tasks

## Files and workspaces

Choose My files or a shared workspace in the main navigation. Create folders, upload files or download a copy. New file creates a blank whiteboard in the selected workspace and opens it. Other files download.

## Download all your files

**Download all my files**, above the list of files, saves the newest version of every file in the
encrypted workspaces you tick, with its real name and folders. Files in the trash and older
versions are not included. The files are saved without encryption: anyone who can use the computer
or phone can read them.

- Chrome and Edge on a computer save into a folder that you choose, whatever the size. Files that
  are already there are never changed.
- Other browsers make zip files of about 1 GiB. Save each one when the page asks; the next is
  made after that. Single files over 3.5 GiB (500 MiB on a phone) can't be saved this way, and
  the page names them before it starts.
- Keep the page open until it finishes. When you stop it, or the connection stays away for more
  than about five minutes, start it again in the same browser and choose the same folder: it goes
  on with what is missing.
- At the end the page lists every file that could not be saved, and why. Save this list and send
  it to support if a file is damaged or missing.
- Some names can't be used on every computer. A forbidden character becomes `_`, a reserved name
  gets a `_`, a name over 240 bytes is cut, and of two names in one folder that differ only in
  upper and lower case the second gets a number, such as `photo (2).jpg`. The list shows them.
- The saved files carry the date of the download, because encrypted files keep no other.
- A workspace this browser has never opened before is not included until you open it once.

## Permissions

Shared workspaces belong to the workspace, so files survive employee offboarding. Reader, editor and manager group grants control access. An application administrator does not gain document content access merely by administering the service. Manage people and groups in KyIdentity and grants in KyDrive.

## Versions, trash and devices

Use versions and trash to recover earlier content; both count toward quota. Linked desktop and Android clients have their own enrolment and revocation workflows. Confirm server/client compatibility before depending on automatic desktop saves.

Signing out everywhere (KyIdentity's Sign out other sessions, a password change or reset, or an administrator revoking your sessions) disconnects every linked computer and phone, and each must be linked again. Files on a computer stay. It also ends the service tokens you made or renewed. An ordinary sign-out ends none of these.

A service token, which a workspace manager makes for a script, also ends when a manager revokes it, after 90 days, and when you lose the access to the workspace that it uses.

## Backups

Recovery needs the sealed metadata capsule and its exact bound Restic bulk snapshot. Retain snapshots named by retained capsules. A NAS-local copy is not independent of NAS failure.

## Export during hosted account deletion

The shared-service tenancy work includes a restricted KyIdentity export sign-in. When
KyIdentity admits you during scheduled deletion, sign in to KyDrive normally: it downloads
`My-files.zip` instead of opening the drive. The export contains your My files, including
trash and every retained version. `manifest.json` records the folder hierarchy and current
revision; `files/<file ID>/<revision>/<name>` contains each version. Shared workspaces and
files that other people shared with you are outside this personal export.

The session lasts at most one hour and permits only export, checking your own sign-in and
signing out. Editing, sharing and linking new devices remain unavailable. Deletion, account
erasure or expiry ends export access. An archive over 10 GiB is refused.
This is tenancy groundwork; the shared-service startup and acceptance gates remain pending.
Self-hosted single-tenant installs keep their existing download and sign-in behavior.
