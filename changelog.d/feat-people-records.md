Changed

- **An encrypted workspace with many changes of its members opens faster.** The check of 97 changes
  takes 0.14 s instead of 0.8 s.
- **`pkg/vaultclient`: a vault has a kind.** `CreateVault` takes `vault.Workspace` or `vault.People`,
  and `Session.Kind` says what the founder signed. KyDrive serves `Workspace` vaults only, so
  nothing changes for people. `vault.VerifyRecord` and `Record.Sign` are now methods of the kind.
- **Several people saving in one encrypted workspace no longer get in each other's way.** Each save needs the
  newest state of the workspace, so of two at the same moment one was refused and had to start again. The page
  now waits for its turn first; when that takes more than five seconds, it says how many come before it. With an
  older server, or when the server doesn't answer, it saves as before. Most of an upload is sent
  before the turn, so a slow connection holds nobody up. Database schema 65.
