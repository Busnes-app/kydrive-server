# Everyday tasks

## Files and workspaces

Choose My files or a shared workspace in the main navigation. Create folders, upload files or download a copy. New file creates a blank whiteboard in the selected workspace and opens it. Other files download.

## Download all your files

**Download all my files**, above the list of files, saves the newest version of every file in the
encrypted workspaces and shared folders you tick, with its real name and folders. Files in the trash and older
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
- For a workspace this browser has never opened before, or one that was restored without some
  changes, the page says so and includes it only when you choose **Include it**.

## Permissions

Shared workspaces belong to the workspace, so files survive employee offboarding. Reader, editor and manager group grants control access. An application administrator does not gain document content access merely by administering the service. Manage people and groups in KyIdentity and grants in KyDrive.

## Versions, trash and devices

Use versions and trash to recover earlier content; both count toward quota. So does an encrypted file whose upload was cut off at the very end, for up to 30 days, although no folder shows it. Linked desktop and Android clients have their own enrolment and revocation workflows. Confirm server/client compatibility before depending on automatic desktop saves.

Signing out everywhere (KyIdentity's Sign out other sessions, a password change or reset, a reset of your second factor, or an administrator revoking your sessions) disconnects every linked computer and phone, and each must be linked again. Files on a computer stay, unless an administrator chose **Revoke sessions**: that removes them, as if the account were disabled. It also ends the service tokens you made or renewed. An ordinary sign-out ends none of these.

A service token, which a workspace manager makes for a script, also ends when a manager revokes it, after 90 days, and when you lose the access to the workspace that it uses.

## Backups

Recovery needs the sealed metadata capsule and its exact bound Restic bulk snapshot. Retain snapshots named by retained capsules. A NAS-local copy is not independent of NAS failure.

## Download your files after your organization stops

On the shared service, your organization can stop: its plan ended or was refunded, a payment is
late, or its deletion is scheduled. For a limited time (30 days after a plan ends) you can still take
your files out. Sign in to KyDrive as always. Instead of the drive you see **Download your files**:

- **Download all my files** saves the encrypted files of My files and of each shared workspace and
  shared folder you can open, as described above. If the page asks, unlock with your account first: the server can't
  open these files.
- **Download My files as a zip** appears when your My files is not encrypted. `My-files.zip` holds
  every version and the trash. `manifest.json` records the folders and the current revision;
  `files/<file ID>/<revision>/<name>` contains each version. An archive over 10 GiB is refused.

You can't change, share or link anything there. The sign-in ends after one hour; sign in again and
start the download again, and it goes on where it stopped. When your organization is deleted, or the
time is over, this ends too. If you were signed in when your organization stopped, sign out first.

Self-hosted single-tenant installs keep their existing download and sign-in behavior.
