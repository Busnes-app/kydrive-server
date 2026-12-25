Changed

- **A save in an encrypted workspace that was refused or interrupted no longer leaves a mark for good.** Every
  change and every file version now names the place in the workspace's history it was made for, and is worth
  nothing anywhere else. Before, each refused save was noted for good, up to about 2,000 for a workspace and
  2,800 for an account, after which it was read-only. Those notes stay valid and no new ones are added. When
  several people save at once, only the signature is made again, not the encryption and the upload. If a
  change that was reported as not saved is there after all, the page says so and the workspace stays open.
  **Stop every old server before this update, and don't go back to an older one after it:** it can't read a
  workspace in which somebody has saved since. A page that was open during the update asks to be reloaded.
- **An upload into an encrypted workspace that was interrupted while it was being saved is saved after all.** If the
  server never got the request, or answered that it was busy, the page noted the file version as cancelled and then sent
  the same one again. The workspace then stayed closed with "A change this device cancelled was saved
  anyway". The page now saves the file again by itself.
  It says that the file may already be saved only while that isn't known, and an upload that was given up takes no
  storage any more.
