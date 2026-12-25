Added

- **`pkg/vaultclient`: a vault has a kind.** `CreateVault` takes `vault.Workspace` or `vault.People`,
  and `Session.Kind` says what the founder signed. `vault.VerifyRecord` and `Record.Sign` are now methods of the kind.
- **The server side of encrypted folders that people share with each other**, for multi-tenant servers.
  Off by default (`KYDRIVE_PEOPLE_FOLDERS`), and the pages to use it come later. Such a folder needs
  no administrator and no workspace: its managers decide who is in it. Whoever leaves can open nothing
  more at once, and the others only read until a manager's page has made a new key. Switch it on only
  when every replica runs this release, and don't go back to an older one afterwards
  (`docs/VAULT-INTEGRATION.md`, "People folders").
- **A shared folder stays open for its other members after one account is erased.** The others
  check the folder's signed member history, so KyDrive keeps the erased account's ID and public
  key while a folder names it, and deletes the key with the last such folder. The encrypted
  recovery copy still goes at once. The audit entry says `vault_key=kept`. The next manager who
  opens the folder takes the erased account out before anything else gets a new key. Hosted only; no
  schema change. Stop every older replica before the first new one starts
  (`docs/DEPLOYMENT.md`).
