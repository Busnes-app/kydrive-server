Fixed

- **An encrypted workspace opens for new people again after a restore, also when a former member's key
  was lost.** If somebody made or replaced their key after the backup and their account was deleted
  since, nobody could open the workspace in a new browser. Now a browser that opened it before gives
  the public key back (`docs/RESTORE.md`).
