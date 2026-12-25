Fixed

- **A shared folder stays open for its other members after one account is erased.** The others
  check the folder's signed member history, so KyDrive keeps the erased account's ID and public
  key while a folder names it, and deletes the key with the last such folder. The encrypted
  recovery copy goes as soon as the erasure is reported. The audit entry says `vault_key=kept`. The next manager who
  opens the folder takes the erased account out before anything else gets a new key; one who
  replaced their own key and is the only one puts that in first. Hosted only; no
  schema change. Stop every older replica before the first new one starts
  (`docs/DEPLOYMENT.md`).
