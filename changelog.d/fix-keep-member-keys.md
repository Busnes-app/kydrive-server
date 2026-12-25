Fixed

- **A shared folder stays open for its other members after one account is erased.** The others
  check the folder's signed member history, so KyDrive keeps the erased account's ID and public
  key while a folder names it, and deletes the key with the last such folder. The encrypted
  recovery copy goes as soon as the erasure is reported. The audit entry says `vault_key=kept`.
  Erasures exist on the shared service only; no schema change. Stop every older replica before
  the first new one starts (`docs/DEPLOYMENT.md`).
- **Nobody without an account gets a new key of an encrypted workspace, on self-hosted servers too.** The
  next manager who opens the workspace takes an erased or deleted account out before anything else gets a
  new key; a manager who replaced their own key, with no other who can act, puts that in first. The web
  page does this by itself. Until then the server answers 409 to other changes that give out a new key.
