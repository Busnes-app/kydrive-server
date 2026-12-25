Added

- **The server side of encrypted folders that people share with each other**, for multi-tenant servers.
  Off by default (`KYDRIVE_PEOPLE_FOLDERS`), and the pages to use it come later. Such a folder needs
  no administrator and no workspace: its managers decide who is in it. Whoever leaves can open nothing
  more at once, and the others only read until a manager's page has made a new key. Switch it on only
  when every replica runs this release, and don't go back to an older one afterwards
  (`docs/VAULT-INTEGRATION.md`, "People folders").
