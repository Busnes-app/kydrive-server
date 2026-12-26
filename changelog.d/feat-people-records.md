Changed

- **An encrypted workspace with many changes of its members opens faster.** The check of 97 changes
  takes 0.14 s instead of 0.8 s.
- **`pkg/vaultclient`: a vault has a kind.** `CreateVault` takes `vault.Workspace` or `vault.People`,
  and `HistoryInput.Kind` (and `vaulttest.Config.Kind`) must say what a vault is opened as: one
  signed for the other kind is refused. KyDrive serves `Workspace` vaults only, so nothing changes
  for people. `vault.VerifyRecord` and `Record.Sign` are now methods of the kind.
