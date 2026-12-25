Fixed

- **A shared folder stays open for its other members after one account is erased.** The others
  check the folder's signed member history, so KyDrive keeps the erased account's ID and public
  key while a folder names it, and deletes the key with the last such folder. The encrypted
  recovery copy still goes at once. The audit entry says `vault_key=kept`. The next manager who
  opens the folder takes the erased account out before anything else gets a new key. Hosted only; no
  schema change. Stop every older replica before the first new one starts
  (`docs/DEPLOYMENT.md`).
